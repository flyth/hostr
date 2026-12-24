package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Content that has been uploaded but not published yet, and the storage limit.
//
// They share one record: who uploaded which content, and how much it weighs. It
// is what lets a scoped token publish what it uploaded without also being able
// to publish anything it merely knows the hash of, and it is the part of an
// account's storage that no manifest accounts for.
//
// ponytail: in memory, so a restart forgets it. A scoped token's unpublished
// uploads are then asked for again, and leftovers go uncounted until the sweep
// takes them, which on a site that never published anything is not before it
// does. Write it down if restarts ever become frequent enough to notice.

type stagedKey struct{ who, hash string }

type stagedBlob struct {
	size int64
	at   time.Time
}

type staging struct {
	blobs map[stagedKey]stagedBlob
	bytes int64 // sum of their footprints
}

func (sg *staging) drop(k stagedKey) {
	if b, ok := sg.blobs[k]; ok {
		sg.bytes -= footprint(b.size)
		delete(sg.blobs, k)
	}
}

// uploader is whose uploads a token's are. Every scoped token stands alone. All
// other callers share the empty name: they can see the whole site anyway, so
// there is nothing to keep apart and any of them may publish what another sent.
func (t *Token) uploader() string {
	if t == nil || len(t.Scopes) == 0 {
		return ""
	}
	return t.ID
}

// stage records an upload. The caller holds the site lock, which is what keeps
// a collection from running between the blob landing and this.
func (st *Storage) stage(siteID, who, hash string, size int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sg := st.staged[siteID]
	if sg == nil {
		sg = &staging{blobs: map[stagedKey]stagedBlob{}}
		st.staged[siteID] = sg
	}
	k := stagedKey{who, hash}
	sg.drop(k)
	sg.blobs[k] = stagedBlob{size: size, at: time.Now()}
	sg.bytes += footprint(size)
}

// unstage forgets uploads that a manifest now accounts for.
func (st *Storage) unstage(siteID, who string, set map[string]FileEntry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if sg := st.staged[siteID]; sg != nil {
		for _, e := range set {
			sg.drop(stagedKey{who, e.Hash})
		}
	}
}

// stagedBytes is what unstage would release.
func (st *Storage) stagedBytes(siteID, who string, set map[string]FileEntry) int64 {
	st.mu.RLock()
	defer st.mu.RUnlock()
	var n int64
	if sg := st.staged[siteID]; sg != nil {
		seen := map[string]bool{}
		for _, e := range set {
			if b, ok := sg.blobs[stagedKey{who, e.Hash}]; ok && !seen[e.Hash] {
				seen[e.Hash] = true
				n += footprint(b.size)
			}
		}
	}
	return n
}

// known is the content a scoped token may refer to by hash: what its scopes
// publish, and what it uploaded itself. For anything else a hash must get the
// same answer as one that exists nowhere, or naming hashes becomes a way to
// find out what the rest of the site holds — and then to read it.
func (st *Storage) known(siteID string, t *Token, m *Manifest) map[string]bool {
	known := map[string]bool{}
	for p, e := range m.Files {
		if t.allowsFile(p) {
			known[e.Hash] = true
		}
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if sg := st.staged[siteID]; sg != nil {
		for k := range sg.blobs {
			if k.who == t.uploader() {
				known[k.hash] = true
			}
		}
	}
	return known
}

// inUse is every hash that must stay on disk: published, or staged by anyone.
func (st *Storage) inUse(siteID string, m *Manifest) map[string]bool {
	use := make(map[string]bool, len(m.Files))
	for _, e := range m.Files {
		use[e.Hash] = true
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if sg := st.staged[siteID]; sg != nil {
		for k := range sg.blobs {
			use[k.hash] = true
		}
	}
	return use
}

// sweepStaged gives up on uploads nobody published in time, and removes any
// other blob of that age no manifest refers to.
func (st *Storage) sweepStaged(siteID string, cutoff time.Time) int {
	lk := st.siteLock(siteID)
	lk.Lock()
	defer lk.Unlock()

	expired := map[string]bool{}
	st.mu.Lock()
	if sg := st.staged[siteID]; sg != nil {
		for k, b := range sg.blobs {
			if b.at.Before(cutoff) {
				sg.drop(k)
				expired[k.hash] = true
			}
		}
	}
	st.mu.Unlock()

	// Read strictly, from disk. A manifest that cannot be read must not cost a
	// site its files, and neither must one that is missing: it may be on its way
	// back from a backup. Then only what is known to be an abandoned upload goes.
	m, err := st.loadManifest(siteID)
	if errors.Is(err, os.ErrNotExist) {
		cutoff = time.Time{}
	} else if err != nil {
		return 0
	}
	live := st.inUse(siteID, m)
	removed := 0
	_ = filepath.WalkDir(filepath.Join(st.siteDir(siteID), "blobs"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || live[d.Name()] || strings.HasPrefix(d.Name(), ".") {
			return nil //nolint:nilerr // clear what can be cleared; temporaries are SweepUploads' own
		}
		if !expired[d.Name()] {
			if info, err := d.Info(); err != nil || info.ModTime().After(cutoff) {
				return nil //nolint:nilerr // recent, or already gone
			}
		}
		if os.Remove(p) == nil {
			removed++
		}
		return nil
	})
	return removed
}

// ---- storage limit ----

var errNoRoom = errors.New("storage limit reached for the account that owns this site; delete something or ask the operator to raise HOSTR_MAX_STORAGE")

// fileOverhead is charged per file on top of its size. It roughly stands for the
// disk block a tiny file occupies and its row in the manifest, without which
// millions of empty files would count as nothing.
const fileOverhead = 4 << 10

func footprint(size int64) int64 { return size + fileOverhead }

// footprint is what the published files count for. It adds up paths, not
// blobs: were duplicates free, a scoped token could upload a guess, watch how
// much room is left, and learn whether the site already held it.
func (m *Manifest) footprint() int64 {
	return m.Usage() + int64(len(m.Files))*fileOverhead
}

// held is everything a site counts for: parts of unfinished uploads, staged
// content, published files. They are read in the order content moves through
// them, so that something on the move is counted twice rather than not at all.
func (st *Storage) held(siteID string) int64 {
	var n int64
	_ = filepath.WalkDir(filepath.Join(st.siteDir(siteID), "uploads"), func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil //nolint:nilerr // most sites have no uploads; a part still arriving is reserved instead
		}
		if info, err := d.Info(); err == nil {
			n += footprint(info.Size())
		}
		return nil
	})
	st.mu.RLock()
	if sg := st.staged[siteID]; sg != nil {
		n += sg.bytes
	}
	st.mu.RUnlock()
	return n + st.Manifest(siteID).held
}

// reserve sets n bytes aside for a site while they are being written, or says
// there is no room. The limit covers every site of the account that owns this
// one — per site it would only cost a hoarder another site.
//
// ponytail: a fresh sum each time, a few map reads and directory listings per
// site the account owns, under a lock that only makes that account wait. Keep a
// running total if someone ever owns thousands.
func (st *Storage) reserve(siteID string, n int64) (release func(), err error) {
	if st.limit <= 0 || n <= 0 {
		return func() {}, nil
	}
	owner, _ := st.siblings(siteID)
	if owner == "" {
		return nil, errNotFound // deleted while this was on its way
	}
	lk := st.siteLock("owner/" + owner)
	lk.Lock()
	defer lk.Unlock()
	st.mu.RLock()
	total := st.reserved[owner] + n
	st.mu.RUnlock()
	_, sites := st.siblings(siteID)
	for _, id := range sites {
		total += st.held(id)
	}
	if total > st.limit {
		return nil, errNoRoom
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.reserved[owner] += n
	return func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.reserved[owner] -= n; st.reserved[owner] <= 0 {
			delete(st.reserved, owner)
		}
	}, nil
}

// fits checks for room without taking it, so that an upload which cannot
// succeed is refused before it is sent.
func (st *Storage) fits(siteID string, n int64) error {
	release, err := st.reserve(siteID, n)
	if err == nil {
		release()
	}
	return err
}

// metered reserves room for an upload as its bytes arrive. Reserving what the
// client declares would be simpler, and would let anyone lock up an account's
// whole allowance by announcing uploads and sending nothing.
type metered struct {
	r       io.Reader
	reserve func() (func(), error)
	left    int64
	release []func()
}

const meterStep = 1 << 20

func (st *Storage) meter(siteID string, r io.Reader) *metered {
	return &metered{r: r, reserve: func() (func(), error) { return st.reserve(siteID, meterStep) }}
}

func (m *metered) Read(p []byte) (int, error) {
	if m.left == 0 {
		release, err := m.reserve()
		if err != nil {
			return 0, err
		}
		m.release = append(m.release, release)
		m.left = meterStep - fileOverhead
	}
	if int64(len(p)) > m.left {
		p = p[:m.left]
	}
	n, err := m.r.Read(p)
	m.left -= int64(n)
	return n, err
}

// Close gives the reservations back, once what arrived is counted elsewhere.
func (m *metered) Close() {
	for _, f := range m.release {
		f()
	}
}
