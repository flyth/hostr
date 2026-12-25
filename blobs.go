package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Blobs are content-addressed but namespaced *per site*, not globally. A shared
// store would dedupe a little better across a user's sites, and would also let
// any tenant probe whether a given file exists anywhere on the server by
// uploading it and watching for a dedupe hit. Per-site keeps the interesting
// dedupe (redeploys of the same site) and removes the oracle.
//
//	<data>/sites/<siteID>/blobs/<hh>/<sha256>
//	<data>/sites/<siteID>/manifest.json

type FileEntry struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

type Manifest struct {
	Version int                  `json:"version"`
	Updated time.Time            `json:"updated"`
	Files   map[string]FileEntry `json:"files"`

	held int64 // footprint, worked out once when the manifest is loaded or published
}

type Storage struct {
	root string

	// limit is how many bytes the sites of one account may hold together, zero
	// for no limit. siblings names a site's owner and every site they own.
	limit    int64
	siblings func(siteID string) (owner string, sites []string)
	reserved map[string]int64 // owner -> bytes arriving right now, guarded by mu

	mu    sync.RWMutex
	cache map[string]*Manifest   // siteID -> manifest, populated on read
	locks map[string]*sync.Mutex // siteID -> deploy lock, see siteLock
	// staged is what has been uploaded and not published, see staged.go. gone
	// marks deleted sites, so a write still in flight does not bring one back.
	staged map[string]*staging
	gone   map[string]bool
}

func newStorage(root string) *Storage {
	return &Storage{
		root: root, reserved: map[string]int64{},
		cache: map[string]*Manifest{}, locks: map[string]*sync.Mutex{},
		staged: map[string]*staging{}, gone: map[string]bool{},
	}
}

// siteLock serialises everything that mutates one site's files. Deploy has to
// validate blobs, swap the manifest and garbage collect as one indivisible
// step: without that, one deploy's GC can delete a blob another deploy has
// already validated, leaving a live manifest pointing at a file that no longer
// exists. Per site rather than global so two tenants never wait on each other.
func (st *Storage) siteLock(siteID string) *sync.Mutex {
	st.mu.Lock()
	defer st.mu.Unlock()
	lk, ok := st.locks[siteID]
	if !ok {
		lk = &sync.Mutex{}
		st.locks[siteID] = lk
	}
	return lk
}

func (st *Storage) isGone(siteID string) bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.gone[siteID]
}

var errBadHash = errors.New("hash must be 64 lowercase hex characters")

func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// cleanPath rejects anything that could escape a site's directory or confuse
// the serving layer. Paths must already be clean and relative — the client is
// expected to send `a/b.html`, not `./a/../a/b.html`.
func cleanPath(p string) (string, bool) {
	if p == "" || len(p) > 1024 {
		return "", false
	}
	if strings.ContainsAny(p, "\x00\\") {
		return "", false
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "", false
	}
	if path.Clean(p) != p {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return p, true
}

func (st *Storage) siteDir(siteID string) string {
	return filepath.Join(st.root, "sites", siteID)
}

func (st *Storage) blobPath(siteID, hash string) string {
	return filepath.Join(st.siteDir(siteID), "blobs", hash[:2], hash)
}

func (st *Storage) manifestPath(siteID string) string {
	return filepath.Join(st.siteDir(siteID), "manifest.json")
}

func (st *Storage) HasBlob(siteID, hash string) bool {
	if !validHash(hash) {
		return false
	}
	_, err := os.Stat(st.blobPath(siteID, hash))
	return err == nil
}

// PutBlob streams r to disk, verifying that its content really hashes to
// `hash`. A mismatch is discarded — the server never takes the client's word
// for what it uploaded, which is what makes the "skip what's already there"
// protocol safe. who is the uploader the content is staged for.
func (st *Storage) PutBlob(siteID, who, hash string, r io.Reader) (int64, error) {
	if !validHash(hash) {
		return 0, errBadHash
	}
	dst := st.blobPath(siteID, hash)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".upload-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		return 0, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		return 0, errBadHash
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return 0, err
	}

	lk := st.siteLock(siteID)
	lk.Lock()
	defer lk.Unlock()
	if st.isGone(siteID) {
		return 0, errNotFound
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return 0, err
	}
	st.stage(siteID, who, hash, n)
	return n, nil
}

func (st *Storage) OpenBlob(siteID, hash string) (*os.File, error) {
	if !validHash(hash) {
		return nil, errBadHash
	}
	return os.Open(st.blobPath(siteID, hash))
}

func (st *Storage) Manifest(siteID string) *Manifest {
	st.mu.RLock()
	m, ok := st.cache[siteID]
	st.mu.RUnlock()
	if ok {
		return m
	}
	m, err := st.loadManifest(siteID)
	st.mu.Lock()
	defer st.mu.Unlock()
	// A deploy may have published while this was reading. Its manifest is the
	// newer one, and caching ours over it would undo that deploy.
	if cur, ok := st.cache[siteID]; ok {
		return cur
	}
	if err == nil || errors.Is(err, os.ErrNotExist) {
		st.cache[siteID] = m
	}
	return m
}

// errManifest keeps a site that cannot be read from being mistaken for an empty
// one, which the next publish would then make true.
var errManifest = errors.New("this site's manifest cannot be read; the operator has to restore or remove its manifest.json")

// loadManifest reads a manifest from disk. It is never nil: a site that has
// published nothing has an empty one, and the error is os.ErrNotExist.
func (st *Storage) loadManifest(siteID string) (*Manifest, error) {
	empty := &Manifest{Files: map[string]FileEntry{}}
	b, err := os.ReadFile(st.manifestPath(siteID))
	if err != nil {
		return empty, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return empty, err
	}
	if m.Files == nil {
		m.Files = map[string]FileEntry{}
	}
	m.held = m.footprint()
	return &m, nil
}

// scopePrefix turns a scope into the path prefix its files live under. The
// empty scope is the site root and yields an empty prefix, which every
// HasPrefix test below then matches — that is exactly the whole-site
// behaviour deploy has always had.
func scopePrefix(scope string) (string, bool) {
	if scope == "" {
		return "", true
	}
	sc, ok := cleanPath(scope)
	if !ok {
		return "", false
	}
	return sc + "/", true
}

// Deploy replaces a site's file set, or — with a scope — just the subtree under
// it, leaving everything else untouched. Every referenced blob must already be
// uploaded; anything the new manifest drops is garbage collected, which is how
// deletions propagate. Paths in `files` are relative to the scope.
func (st *Storage) Deploy(siteID string, by *Token, scope string, files map[string]FileEntry) (*Manifest, int, error) {
	prefix, ok := scopePrefix(scope)
	if !ok {
		return nil, 0, errors.New("illegal scope: " + scope)
	}
	// Path and hash shapes are pure checks, so do them before queueing on the
	// lock — a malformed request should not wait behind someone else's deploy.
	// Cleaning the *joined* path is what stops `../` in a scoped upload from
	// landing outside its subtree.
	clean := make(map[string]FileEntry, len(files))
	for p, e := range files {
		cp, ok := cleanPath(prefix + p)
		if !ok || !strings.HasPrefix(cp, prefix) {
			return nil, 0, errors.New("illegal path: " + p)
		}
		if !validHash(e.Hash) {
			return nil, 0, errBadHash
		}
		clean[cp] = e
	}
	return st.commit(siteID, by, clean, func(cur map[string]FileEntry) error {
		for p := range cur {
			if strings.HasPrefix(p, prefix) {
				delete(cur, p)
			}
		}
		// A file whose path is exactly the scope name is not under the prefix,
		// but serving resolves a bare path before a directory index, so
		// leaving it behind would let it shadow every URL in the scope this
		// deploy just published.
		delete(cur, scope)
		for p, e := range clean {
			cur[p] = e
		}
		return nil
	})
}

// Patch adds or replaces the listed files and deletes the listed paths, and
// touches nothing else. A delete entry ending in "/" removes that whole
// subtree; "/" on its own is every file in the site.
func (st *Storage) Patch(siteID string, by *Token, set map[string]FileEntry, del []string) (*Manifest, int, error) {
	clean := make(map[string]FileEntry, len(set))
	for p, e := range set {
		cp, ok := cleanPath(p)
		if !ok {
			return nil, 0, errors.New("illegal path: " + p)
		}
		if !validHash(e.Hash) {
			return nil, 0, errBadHash
		}
		clean[cp] = e
	}
	prefixes := make([]string, 0, len(del))
	exact := make([]string, 0, len(del))
	for _, d := range del {
		if d == "/" {
			prefixes = append(prefixes, "")
			continue
		}
		if strings.HasSuffix(d, "/") {
			cp, ok := cleanPath(strings.TrimSuffix(d, "/"))
			if !ok {
				return nil, 0, errors.New("illegal path: " + d)
			}
			prefixes = append(prefixes, cp+"/")
			continue
		}
		cp, ok := cleanPath(d)
		if !ok {
			return nil, 0, errors.New("illegal path: " + d)
		}
		exact = append(exact, cp)
	}
	return st.commit(siteID, by, clean, func(cur map[string]FileEntry) error {
		for _, p := range exact {
			delete(cur, p)
		}
		for _, pre := range prefixes {
			for p := range cur {
				if strings.HasPrefix(p, pre) {
					delete(cur, p)
				}
			}
		}
		for p, e := range clean {
			cur[p] = e
		}
		return nil
	})
}

// commit applies mutate to a copy of the live file set and publishes the
// result as the next version. Read-modify-write has to happen inside the site
// lock or two concurrent scoped deploys would each merge onto a stale base and
// the later one would silently drop the earlier one's files.
//
// set is the content mutate introduces, and by the token introducing it.
func (st *Storage) commit(siteID string, by *Token, set map[string]FileEntry, mutate func(map[string]FileEntry) error) (*Manifest, int, error) {
	lk := st.siteLock(siteID)
	lk.Lock()
	defer lk.Unlock()
	if st.isGone(siteID) {
		return nil, 0, errNotFound
	}

	st.mu.RLock()
	prev := st.cache[siteID]
	st.mu.RUnlock()
	if prev == nil {
		var err error
		if prev, err = st.loadManifest(siteID); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w (%v)", errManifest, err)
		}
	}

	who := by.uploader()
	if who != "" {
		known := st.known(siteID, by, prev)
		for p, e := range set {
			if !known[e.Hash] {
				return nil, 0, errMissingContent(p)
			}
		}
	}

	next := make(map[string]FileEntry, len(prev.Files))
	for p, e := range prev.Files {
		next[p] = e
	}
	if err := mutate(next); err != nil {
		return nil, 0, err
	}

	// Blob presence is checked *inside* the lock. A deploy that raced with
	// another one and lost its uploads fails here rather than publishing a
	// manifest that points at collected files. Entries carried over unchanged
	// were live a moment ago and cannot have been collected under this lock,
	// so only the new ones need a stat.
	changed := false
	for p, e := range next {
		if pe, ok := prev.Files[p]; ok && pe.Hash == e.Hash {
			next[p] = pe // not e: its size is whatever the client says
			continue
		}
		changed = true
		info, err := os.Stat(st.blobPath(siteID, e.Hash))
		if err != nil || !validHash(e.Hash) {
			return nil, 0, errMissingContent(p)
		}
		// The size comes from disk, never from the client. The storage limit
		// adds these up, and taking them on trust would let a caller report a
		// negative total or a one-byte file that is really two hundred
		// megabytes.
		e.Size = info.Size()
		next[p] = e
	}
	if !changed && len(next) == len(prev.Files) {
		// Nothing actually moved: no new version, no rewrite, no sweep. A
		// no-op push or a delete that matched nothing should not churn the
		// manifest or make the site look freshly deployed.
		st.unstage(siteID, who, set)
		return prev, 0, nil
	}

	m := &Manifest{Version: prev.Version + 1, Updated: time.Now().UTC(), Files: next}
	m.held = m.footprint()
	// Publishing a staged upload moves it from one column to the other. Only
	// what is left over — the same content under more names — is growth.
	release, err := st.reserve(siteID, m.held-prev.held-st.stagedBytes(siteID, who, set))
	if err != nil {
		return nil, 0, err
	}
	defer release()

	if err := os.MkdirAll(st.siteDir(siteID), 0o700); err != nil {
		return nil, 0, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, 0, err
	}
	tmp := st.manifestPath(siteID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return nil, 0, err
	}
	if err := os.Rename(tmp, st.manifestPath(siteID)); err != nil {
		return nil, 0, err
	}
	st.mu.Lock()
	st.cache[siteID] = m
	st.mu.Unlock()
	st.unstage(siteID, who, set)

	// GC runs after the manifest swap: a crash halfway leaves orphan blobs
	// (harmless, the sweep takes them) rather than a manifest pointing at a
	// file that is already gone.
	return m, st.gc(siteID, m, prev), nil
}

// errMissingContent is the one answer to a hash that cannot be published,
// whether it is absent or merely not the caller's to know about.
func errMissingContent(p string) error {
	return errors.New("missing uploaded content for " + p + "; re-run the deploy")
}

// gc removes what prev, the manifest being replaced, referred to and nothing
// uses any more. Content no manifest has ever referred to is not its business:
// that may be staged for a deploy still on its way, and the sweep takes it once
// it is old. Nor does it walk the store, which would let a scoped token tell from
// the time a delete takes whether the rest of the site holds the same content.
func (st *Storage) gc(siteID string, m, prev *Manifest) int {
	live := st.inUse(siteID, m)
	removed := 0
	for _, e := range prev.Files {
		if !live[e.Hash] && os.Remove(st.blobPath(siteID, e.Hash)) == nil {
			removed++
		}
	}
	return removed
}

// Entry is one row of a directory listing: a file, or a directory summarised
// by what it holds.
type Entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir,omitempty"`
	Size  int64  `json:"size"`
	Files int    `json:"files,omitempty"` // directories only
	Hash  string `json:"hash,omitempty"`  // files only
}

// List returns the immediate children of a directory, directories first and
// each group by name. The manifest is a flat path map, so a listing is a
// prefix scan plus a split on the next separator — no tree to keep in sync.
// The bool reports whether the directory exists at all.
func (m *Manifest) List(dir string) ([]Entry, bool) {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	dirs := map[string]*Entry{}
	files := []Entry{}
	// The root always exists, even on a site with nothing in it yet —
	// otherwise a fresh site's browser opens on an error instead of an empty
	// folder.
	found := dir == ""
	for p, e := range m.Files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		found = true
		rest := p[len(prefix):]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			d, ok := dirs[rest[:i]]
			if !ok {
				d = &Entry{Name: rest[:i], Dir: true}
				dirs[rest[:i]] = d
			}
			d.Size += e.Size
			d.Files++
			continue
		}
		files = append(files, Entry{Name: rest, Size: e.Size, Hash: e.Hash})
	}
	out := make([]Entry, 0, len(dirs)+len(files))
	for _, d := range dirs {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return append(out, files...), found
}

// HasDir reports whether any file lives under a directory, without building
// the listing. Serving asks this on every miss, so it stops at the first hit
// rather than walking a manifest that may hold a hundred thousand paths.
func (m *Manifest) HasDir(dir string) bool {
	if dir == "" {
		return true
	}
	prefix := dir + "/"
	for p := range m.Files {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// Usage reports the on-disk byte total of a site's live files.
func (m *Manifest) Usage() int64 {
	var n int64
	for _, e := range m.Files {
		n += max(e.Size, 0) // older versions stored what the client claimed
	}
	return n
}

func (st *Storage) DeleteSite(siteID string) error {
	lk := st.siteLock(siteID)
	lk.Lock()
	defer lk.Unlock()

	st.mu.Lock()
	delete(st.cache, siteID)
	delete(st.staged, siteID)
	st.gone[siteID] = true
	st.mu.Unlock()
	// ponytail: the lock entry stays behind — dropping it would hand a
	// concurrent deploy a different mutex and undo the serialisation. It is
	// one pointer per site ever created.
	return os.RemoveAll(st.siteDir(siteID))
}
