package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Multipart uploads carry one blob in fixed-size parts, so a large file
// survives a dropped connection and fits through a proxy that caps request
// bodies. There is no "create" call and no upload ID: an upload is identified
// by what it will become, and its state is simply which part files exist.
//
//	GET    /api/sites/{id}/blobs/{hash}/parts?size=N         part size, and which parts arrived
//	PUT    /api/sites/{id}/blobs/{hash}/parts/{part}?size=N  one part, numbered from 1
//	POST   /api/sites/{id}/blobs/{hash}/parts?size=N         assemble, verify, store
//	DELETE /api/sites/{id}/blobs/{hash}/parts?size=N         abandon
//
//	<data>/sites/<siteID>/uploads/<credential>.<sha256>.<size>.<partSize>/<part>
//
// The credential is part of the name so that one token can neither see that
// another is uploading a given file nor slip a bad part into it — the same
// reason handleCheck will not confirm content outside a token's scopes.

const (
	// partSize is what the common S3 clients default to, and well below what
	// CDNs impose. nginx's 1 MB default has to be raised; see the README.
	partSize = 8 << 20
	// uploadTTL is how long an upload may sit without receiving anything
	// before its parts are deleted: long enough to resume the next morning.
	uploadTTL = 24 * time.Hour
	// maxUploads is how many unfinished uploads one credential may hold on one
	// site, so parts that never add up to a file cannot pile up without bound.
	maxUploads = 100
)

// partTimeout bounds one part, so a stalled sender cannot hold a connection
// forever. It is generous because hostrctl sends several files at once and they
// share the uplink: at four, this still works at about 75 kbit/s. A variable so
// tests need not wait it out.
var partTimeout = time.Hour

var (
	errPartSize       = errors.New("part has the wrong length")
	errMissingParts   = errors.New("some parts have not arrived")
	errTooManyUploads = errors.New("too many unfinished uploads; they expire 24 hours after their last part")
)

type upload struct {
	site, owner, hash string
	size              int64
	who               string // whose staged content the finished file becomes
}

func (u upload) parts() int64          { return (u.size-1)/partSize + 1 }
func (u upload) partLen(n int64) int64 { return min(partSize, u.size-(n-1)*partSize) }

// name includes the part size so that parts cut by a binary with a different
// one are never mistaken for ours; they are left to expire.
func (u upload) name() string {
	return fmt.Sprintf("%s.%s.%d.%d", u.owner, u.hash, u.size, partSize)
}

func (st *Storage) uploadDir(u upload) string {
	return filepath.Join(st.siteDir(u.site), "uploads", u.name())
}

// Parts lists the parts that have arrived whole. Length is checked rather than
// assumed, because a power cut can leave a renamed file short.
func (st *Storage) Parts(u upload) []int64 {
	have := []int64{}
	entries, _ := os.ReadDir(st.uploadDir(u))
	for _, e := range entries {
		n, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil || n < 1 || n > u.parts() {
			continue // a part still being written, under its temporary name
		}
		if info, err := e.Info(); err == nil && info.Size() == u.partLen(n) {
			have = append(have, n)
		}
	}
	slices.Sort(have)
	return have
}

// PutPart stores one part. It lands by rename, so a part either exists in full
// or not at all, and sending one twice is harmless.
func (st *Storage) PutPart(u upload, n int64, r io.Reader) error {
	if err := st.openUpload(u); err != nil {
		return err
	}
	dir := st.uploadDir(u)
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	got, err := io.Copy(tmp, r)
	if err != nil {
		return err
	}
	if got != u.partLen(n) {
		return errPartSize
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, strconv.FormatInt(n, 10)))
}

// openUpload makes room for an upload the first time one of its parts arrives.
// The site lock is what makes counting and creating one step.
func (st *Storage) openUpload(u upload) error {
	dir := st.uploadDir(u)
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	lk := st.siteLock(u.site)
	lk.Lock()
	defer lk.Unlock()
	if st.isGone(u.site) {
		return errNotFound
	}
	entries, _ := os.ReadDir(filepath.Dir(dir))
	open := 0
	for _, e := range entries {
		if e.Name() == u.name() {
			return nil // a parallel part got here first
		}
		if strings.HasPrefix(e.Name(), u.owner+".") {
			open++
		}
	}
	if open >= maxUploads {
		return errTooManyUploads
	}
	return os.MkdirAll(dir, 0o700)
}

// FinishUpload turns a complete set of parts into a blob. The parts are copied
// through PutBlob rather than written in place as they arrive: that is what
// guarantees the bytes hashed are the bytes stored, because a slow request
// still holding a part open has nothing it could write to that ends up live.
//
// One credential assembles one file at a time, which caps the extra disk a burst
// of these can claim. It is not the site's own lock: a token queueing up large
// files must not hold up everyone else's deploys.
func (st *Storage) FinishUpload(u upload) (int64, error) {
	lk := st.siteLock(u.site + "/" + u.owner)
	lk.Lock()
	defer lk.Unlock()

	if int64(len(st.Parts(u))) != u.parts() {
		return 0, errMissingParts
	}
	dir := st.uploadDir(u)
	now := time.Now()
	_ = os.Chtimes(dir, now, now) // not idle: keep the sweep away while this runs

	r := &partReader{dir: dir, parts: u.parts()}
	defer r.Close()
	n, err := st.PutBlob(u.site, u.who, u.hash, r)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, errMissingParts // abandoned while it was being assembled
	}
	// Parts that hash to the wrong thing never will hash to the right one, and
	// nothing says which is at fault. Any other failure — a full disk — keeps
	// them, so the caller can simply try again.
	if err == nil || errors.Is(err, errBadHash) {
		_ = os.RemoveAll(dir)
	}
	return n, err
}

// DropUpload abandons an upload. It waits out one that is being assembled: the
// parts are what that file is counted by until it is stored.
func (st *Storage) DropUpload(u upload) error {
	lk := st.siteLock(u.site + "/" + u.owner)
	lk.Lock()
	defer lk.Unlock()
	return os.RemoveAll(st.uploadDir(u))
}

// partReader reads parts back to back, holding one open at a time: a large
// file has more of them than a process may have descriptors.
type partReader struct {
	dir      string
	n, parts int64
	f        *os.File
}

func (r *partReader) Read(p []byte) (int, error) {
	for {
		if r.f == nil {
			if r.n == r.parts {
				return 0, io.EOF
			}
			f, err := os.Open(filepath.Join(r.dir, strconv.FormatInt(r.n+1, 10)))
			if err != nil {
				return 0, err
			}
			r.f, r.n = f, r.n+1
		}
		n, err := r.f.Read(p)
		if err != io.EOF {
			return n, err
		}
		r.Close()
	}
}

func (r *partReader) Close() {
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
}

// SweepUploads deletes uploads nothing has been added to for uploadTTL, content
// nobody published within that time, and the temporary files a killed process
// leaves among the blobs. Adding a part changes its directory's mtime, which is
// all the bookkeeping the first of those needs.
func (st *Storage) SweepUploads(now time.Time) int {
	cutoff := now.Add(-uploadTTL)
	root := os.DirFS(st.root)
	removed := 0
	for _, pattern := range []string{"sites/*/uploads/*", "sites/*/blobs/*/.upload-*"} {
		stale, _ := fs.Glob(root, pattern)
		for _, p := range stale {
			info, err := fs.Stat(root, p)
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			if os.RemoveAll(filepath.Join(st.root, filepath.FromSlash(p))) == nil {
				removed++
			}
		}
	}
	sites, _ := fs.ReadDir(root, "sites")
	for _, d := range sites {
		removed += st.sweepStaged(d.Name(), cutoff)
	}
	return removed
}

// ---- handlers ----

// writeStorageErr answers the failures that are not about what was sent.
func (s *Server) writeStorageErr(w http.ResponseWriter, site *Site, err error) {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		writeErr(w, http.StatusRequestTimeout, "the upload took too long to arrive")
	case errors.Is(err, errManifest):
		s.log.Printf("site %s: %v", site.ID, err)
		writeErr(w, http.StatusInternalServerError, errManifest.Error())
	case errors.Is(err, errNoRoom):
		writeErr(w, http.StatusInsufficientStorage, err.Error())
	case errors.Is(err, errNotFound):
		writeErr(w, http.StatusNotFound, "no such site")
	default:
		s.log.Printf("upload for site %s: %v", site.ID, err)
		writeErr(w, http.StatusInternalServerError, "could not store file")
	}
}

// upload reads which upload a request is about, answering it when that makes no
// sense. The size limit is applied here, to the whole file and on every call,
// so it cannot be stepped around by sending a file in pieces.
func (s *Server) upload(w http.ResponseWriter, r *http.Request, c caller, site *Site) (upload, bool) {
	u := upload{site: site.ID, owner: c.user.ID, hash: r.PathValue("hash"), who: c.token.uploader()}
	if c.token != nil {
		u.owner = c.token.ID
	}
	if !validHash(u.hash) {
		writeErr(w, http.StatusBadRequest, errBadHash.Error())
		return u, false
	}
	var err error
	if u.size, err = strconv.ParseInt(r.URL.Query().Get("size"), 10, 64); err != nil || u.size < 1 {
		writeErr(w, http.StatusBadRequest, "size must be the length of the whole file in bytes")
		return u, false
	}
	if u.size > s.cfg.MaxUpload {
		writeErr(w, http.StatusRequestEntityTooLarge, "file exceeds the upload limit")
		return u, false
	}
	return u, true
}

func (s *Server) handleListParts(w http.ResponseWriter, r *http.Request, c caller, site *Site) {
	u, ok := s.upload(w, r, c, site)
	if !ok {
		return
	}
	have := s.storage.Parts(u)
	todo := u.size
	for _, n := range have {
		todo -= u.partLen(n)
	}
	if err := s.storage.fits(site.ID, todo); err != nil {
		s.writeStorageErr(w, site, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"part_size": partSize, "parts": u.parts(), "received": have,
	})
}

func (s *Server) handlePutPart(w http.ResponseWriter, r *http.Request, c caller, site *Site) {
	u, ok := s.upload(w, r, c, site)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(r.PathValue("part"), 10, 64)
	if err != nil || n < 1 || n > u.parts() {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("parts are numbered 1 to %d", u.parts()))
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(partTimeout))
	body := s.storage.meter(site.ID, http.MaxBytesReader(w, r.Body, u.partLen(n)))
	defer body.Close()
	err = s.storage.PutPart(u, n, body)
	var tooBig *http.MaxBytesError
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, map[string]any{"part": n, "size": u.partLen(n)})
	case errors.As(err, &tooBig), errors.Is(err, errPartSize):
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("part %d must be exactly %d bytes", n, u.partLen(n)))
	case errors.Is(err, errTooManyUploads):
		writeErr(w, http.StatusTooManyRequests, err.Error())
	default:
		s.writeStorageErr(w, site, err)
	}
}

func (s *Server) handleFinishUpload(w http.ResponseWriter, r *http.Request, c caller, site *Site) {
	u, ok := s.upload(w, r, c, site)
	if !ok {
		return
	}
	n, err := s.storage.FinishUpload(u)
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, map[string]any{"hash": u.hash, "size": n})
	case errors.Is(err, errMissingParts):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, errBadHash):
		writeErr(w, http.StatusBadRequest, "content does not match the declared hash")
	default:
		s.writeStorageErr(w, site, err)
	}
}

func (s *Server) handleDropUpload(w http.ResponseWriter, r *http.Request, c caller, site *Site) {
	u, ok := s.upload(w, r, c, site)
	if !ok {
		return
	}
	if err := s.storage.DropUpload(u); err != nil {
		s.log.Printf("abandoning upload for site %s: %v", site.ID, err)
		writeErr(w, http.StatusInternalServerError, "could not remove the upload")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
