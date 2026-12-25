package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// What has been uploaded but not published: who may publish it, how much of it
// an account may hold, and when it goes away.

func scopedToken(t *testing.T, s *Server, a *api, site string, scopes ...string) *api {
	t.Helper()
	_, secret, err := s.db.CreateToken(a.user, "agent", site, scopes)
	if err != nil {
		t.Fatal(err)
	}
	return &api{t: t, base: a.base, token: secret, user: a.user}
}

// A hash is not a password. A scoped token that names content it neither
// uploaded nor can see gets the same answer whether or not it exists.
func TestScopedTokenCannotPublishContentItOnlyKnowsTheHashOf(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "play", "play.test")
	agent := scopedToken(t, s, alice, id, "docs", "notes")
	files := "/api/sites/" + id + "/files"

	secret := []byte("the secret merger document")
	alice.call("PATCH", files, map[string]any{"set": map[string]FileEntry{"private/m.txt": put(t, alice, id, secret)}}, nil)
	unpublished := put(t, alice, id, []byte("uploaded by alice, not published yet"))

	try := func(path string, e FileEntry) (int, string) {
		var res struct{ Error string }
		code := agent.call("PATCH", files, map[string]any{"set": map[string]FileEntry{path: e}}, &res)
		return code, res.Error
	}
	refused := func(what string, e FileEntry) {
		t.Helper()
		code, msg := try("docs/x", e)
		wantCode, wantMsg := try("docs/x", FileEntry{Hash: strings.Repeat("a", 64)}) // exists nowhere
		if code != 400 || code != wantCode || msg != wantMsg {
			t.Errorf("%s: got %d %q, content that does not exist gets %d %q", what, code, msg, wantCode, wantMsg)
		}
		if code := agent.call("POST", "/api/sites/"+id+"/deploy", map[string]any{
			"scope": "docs", "files": map[string]FileEntry{"x": e},
		}, nil); code != 400 {
			t.Errorf("%s, by deploy: got %d, want 400", what, code)
		}
	}
	refused("content outside the scopes", FileEntry{Hash: sum(secret)})
	refused("someone else's staged upload", unpublished)

	other := scopedToken(t, s, alice, id, "docs")
	theirs := []byte("sent in parts by another scoped token")
	other.call("PUT", partsURL(id, theirs, 1), theirs, nil)
	if code := other.call("POST", partsURL(id, theirs, 0), nil, nil); code != 201 {
		t.Fatalf("finish: got %d", code)
	}
	refused("another scoped token's upload", FileEntry{Hash: sum(theirs)})
	for _, body := range []map[string]any{
		{"set": map[string]FileEntry{"docs/theirs": {Hash: sum(theirs)}}},
		{"delete": []string{"docs/theirs"}},
	} {
		if code := other.call("PATCH", files, body, nil); code != 200 {
			t.Fatalf("publishing and removing what it sent in parts: got %d", code)
		}
	}

	// Having the bytes is a different matter: upload them and they are yours.
	mine := put(t, agent, id, secret)
	var chk struct{ Missing []string }
	agent.call("POST", "/api/sites/"+id+"/check", map[string]any{"hashes": []string{mine.Hash, unpublished.Hash}}, &chk)
	if len(chk.Missing) != 1 || chk.Missing[0] != unpublished.Hash {
		t.Errorf("check should know the token's own upload and nothing else, missing %v", chk.Missing)
	}
	if code, msg := try("docs/x", mine); code != 200 {
		t.Fatalf("publishing its own upload: got %d %q", code, msg)
	}
	if code, msg := try("notes/copy", mine); code != 200 {
		t.Fatalf("copying between its own scopes: got %d %q", code, msg)
	}

	// Deleting it again must not reveal that alice still has a copy: not in the
	// response, and not by the content staying available.
	var res map[string]any
	agent.call("PATCH", files, map[string]any{"delete": []string{"docs/x", "notes/copy"}}, &res)
	if _, leaks := res["removed"]; leaks || res["files"] != 0.0 || res["bytes"] != 0.0 {
		t.Errorf("a scoped write describes more than the scopes: %v", res)
	}
	refused("content it published once and deleted", mine)
	if !s.storage.HasBlob(id, sum(secret)) {
		t.Fatal("alice's copy was collected")
	}
}

// A staged upload stays until it is published, even if the same content is
// deleted elsewhere on the site in the meantime.
func TestStagedUploadSurvivesDeletionElsewhere(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "play", "play.test")
	agent := scopedToken(t, s, alice, id, "docs")
	files := "/api/sites/" + id + "/files"

	e := put(t, alice, id, []byte("shared"))
	alice.call("PATCH", files, map[string]any{"set": map[string]FileEntry{"a": e}}, nil)
	put(t, agent, id, []byte("shared"))
	alice.call("PATCH", files, map[string]any{"delete": []string{"a"}}, nil)
	if code := agent.call("PATCH", files, map[string]any{"set": map[string]FileEntry{"docs/a": e}}, nil); code != 200 {
		t.Fatalf("publish: got %d, want 200", code)
	}
}

func TestStorageLimitCoversTheWholeAccount(t *testing.T) {
	s, ts := newTestServer(t)
	s.storage.limit = 5 << 20
	alice := tenant(t, s, ts, "alice")
	bob := tenant(t, s, ts, "bob")
	one, two := newSite(t, alice, "one", "one.test"), newSite(t, alice, "two", "two.test")
	theirs := newSite(t, bob, "three", "three.test")
	file := func(i int) []byte { return append(make([]byte, 1000<<10), byte(i)) } // just under 1 MiB
	send := func(a *api, site string, b []byte) int {
		return a.call("PUT", "/api/sites/"+site+"/blobs/"+sum(b), b, nil)
	}

	// However many arrive at once and wherever they go, they stop at the limit.
	// Only one goes to the second site, so that emptying the first makes room.
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code := send(alice, []string{one, two}[i/23], file(i)); code != 201 && code != 507 {
				t.Errorf("upload %d: got %d", i, code)
			}
		}()
	}
	wg.Wait()
	if n := s.storage.held(one) + s.storage.held(two); n > s.storage.limit {
		t.Fatalf("account holds %d bytes over a limit of %d", n, s.storage.limit)
	}
	for i := range 24 { // fill whatever the scramble left
		send(alice, one, file(i))
	}
	big := bytes.Repeat([]byte("x"), 1<<20)
	if code := send(alice, two, big); code != 507 {
		t.Fatalf("over the limit: got %d, want 507", code)
	}
	if code := alice.call("GET", partsURL(two, big, 0), nil, nil); code != 507 {
		t.Fatalf("starting a multipart upload over the limit: got %d, want 507", code)
	}
	if code := alice.call("PUT", partsURL(two, big, 1), big, nil); code != 507 {
		t.Fatalf("a part over the limit: got %d, want 507", code)
	}
	if code := send(bob, theirs, big); code != 201 {
		t.Fatalf("another account: got %d, want 201", code)
	}

	// Publishing what is already there is not more storage. Publishing it under
	// enough extra names is: a manifest takes room too.
	set := map[string]FileEntry{}
	for i := range 24 {
		if b := file(i); s.storage.HasBlob(one, sum(b)) {
			set[fmt.Sprint(i)] = FileEntry{Hash: sum(b)}
		}
	}
	if code := alice.call("PATCH", "/api/sites/"+one+"/files", map[string]any{"set": set}, nil); code != 200 {
		t.Fatalf("publishing at the limit: got %d, want 200", code)
	}
	copies := map[string]FileEntry{}
	for _, e := range set {
		for i := range 10 {
			copies[fmt.Sprintf("copy/%d", i)] = e
		}
	}
	if code := alice.call("PATCH", "/api/sites/"+one+"/files", map[string]any{"set": copies}, nil); code != 507 {
		t.Fatalf("publishing past the limit: got %d, want 507", code)
	}
	// And deleting makes room at once.
	if code := alice.call("PATCH", "/api/sites/"+one+"/files", map[string]any{"delete": []string{"/"}}, nil); code != 200 {
		t.Fatalf("delete: got %d", code)
	}
	if code := send(alice, two, big); code != 201 {
		t.Fatalf("after deleting: got %d, want 201", code)
	}
}

// How much room is left must not depend on whether an upload duplicated
// something: a scoped token could otherwise measure what the site holds.
func TestStorageLimitDoesNotRevealDuplicates(t *testing.T) {
	s, ts := newTestServer(t)
	s.storage.limit = 1 << 30
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "play", "play.test")
	agent := scopedToken(t, s, alice, id, "docs")
	files := "/api/sites/" + id + "/files"
	secret := []byte("secret")
	alice.call("PATCH", files, map[string]any{"set": map[string]FileEntry{"private/m": put(t, alice, id, secret)}}, nil)

	measure := func(content []byte) (deltas [3]int64) {
		before := s.storage.held(id)
		put(t, agent, id, content)
		e := put(t, agent, id, content) // sending it again is not more storage
		deltas[0] = s.storage.held(id) - before
		agent.call("PATCH", files, map[string]any{"set": map[string]FileEntry{"docs/x": e}}, nil)
		deltas[1] = s.storage.held(id) - before
		agent.call("PATCH", files, map[string]any{"delete": []string{"docs/x"}}, nil)
		deltas[2] = s.storage.held(id) - before
		return
	}
	if dup, fresh := measure(secret), measure([]byte("a gues")); dup != fresh || dup[0] == 0 || dup[2] != 0 {
		t.Fatalf("usage after upload, publish, delete: %v for content the site has, %v for content it has not", dup, fresh)
	}
}

func TestAbandonedUploadsAreSwept(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "play", "play.test")
	live, staged := put(t, alice, id, []byte("live")), put(t, alice, id, []byte("never published"))
	alice.call("PATCH", "/api/sites/"+id+"/files", map[string]any{"set": map[string]FileEntry{"a": live}}, nil)
	later := time.Now().Add(uploadTTL + time.Minute)

	// A manifest that cannot be read is not a manifest with nothing in it.
	manifest := s.storage.manifestPath(id)
	good, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, good[:len(good)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	s.storage.SweepUploads(later)
	if !s.storage.HasBlob(id, live.Hash) {
		t.Fatal("a damaged manifest cost the site its files")
	}
	// Nor may the next publish, after a restart, take it for an empty site.
	if _, _, err := newStorage(s.storage.root).Patch(id, nil, nil, []string{"x"}); !errors.Is(err, errManifest) {
		t.Errorf("publish over a damaged manifest: got %v", err)
	}
	// One that is missing may be on its way back from a backup.
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	s.storage.SweepUploads(later)
	if !s.storage.HasBlob(id, live.Hash) {
		t.Fatal("a missing manifest cost the site its files")
	}
	if err := os.WriteFile(manifest, good, 0o600); err != nil {
		t.Fatal(err)
	}

	s.storage.SweepUploads(later)
	if s.storage.HasBlob(id, staged.Hash) {
		t.Error("an abandoned upload was kept")
	}
	if !s.storage.HasBlob(id, live.Hash) {
		t.Error("a published file was swept")
	}
	if n, want := s.storage.held(id), footprint(live.Size); n != want {
		t.Errorf("site holds %d after the sweep, want %d", n, want)
	} else if n := newStorage(s.storage.root).held(id); n != want {
		t.Errorf("site holds %d after a restart, want %d", n, want)
	}
}

// The limit adds up the sizes in the manifest, so a client must not be able to
// put its own there by naming a file that has not changed.
func TestPublishedSizesAreNotTheClients(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "play", "play.test")
	a := put(t, alice, id, []byte("a"))
	for i, size := range []int64{1, -1 << 50, 1 << 50, 0} {
		b := put(t, alice, id, fmt.Append(nil, i))
		if code := alice.call("PATCH", "/api/sites/"+id+"/files", map[string]any{
			"set": map[string]FileEntry{"a": {Hash: a.Hash, Size: size}, "b": b},
		}, nil); code != 200 {
			t.Fatalf("publish: got %d", code)
		}
		if got := s.storage.Manifest(id).Files["a"].Size; got != 1 {
			t.Fatalf("declared %d, manifest says %d, want 1", size, got)
		}
	}
}

// Parts count until the file they became does. Dropping them while it is being
// stored would let it in uncounted.
func TestDroppingAnUploadWaitsForItsAssembly(t *testing.T) {
	st := newStorage(t.TempDir())
	b := []byte("content")
	u := upload{site: "s", owner: "o", hash: sum(b), size: int64(len(b))}
	if err := st.PutPart(u, 1, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	site := st.siteLock("s")
	site.Lock() // a long deploy: the assembled file cannot be stored yet
	finished, dropped := make(chan error, 1), make(chan error, 1)
	go func() { _, err := st.FinishUpload(u); finished <- err }()
	assembling := func() bool {
		tmp, _ := filepath.Glob(filepath.Join(st.siteDir("s"), "blobs", "*", ".upload-*"))
		return len(tmp) > 0
	}
	for end := time.Now().Add(5 * time.Second); !assembling() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	go func() { dropped <- st.DropUpload(u) }()
	select {
	case <-dropped:
		t.Error("the parts were dropped from under the assembly")
	case <-time.After(50 * time.Millisecond):
	}
	if n := st.held("s"); n < footprint(u.size) {
		t.Errorf("site holds %d while a file of %d is being stored", n, u.size)
	}
	site.Unlock()
	if err := <-finished; err != nil {
		t.Error(err)
	}
}

// A body that does not say how long it is gets no further than one that does.
func TestUploadIsMeteredThroughout(t *testing.T) {
	st := newStorage(t.TempDir())
	st.limit = 2 * meterStep
	st.siblings = func(id string) (string, []string) { return "owner", []string{id} }
	body := st.meter("s", bytes.NewReader(make([]byte, 3*meterStep)))
	if n, err := io.Copy(io.Discard, body); !errors.Is(err, errNoRoom) || n > st.limit {
		t.Fatalf("took %d bytes with %v", n, err)
	}
	body.Close()
	if err := st.fits("s", st.limit); err != nil {
		t.Fatal("the reservation was not given back")
	}
}

// An upload that outlives its site must not land on disk, where nothing would
// ever count it again.
func TestUploadIntoADeletedSiteLeavesNothing(t *testing.T) {
	st := newStorage(t.TempDir())
	if err := st.DeleteSite("s"); err != nil {
		t.Fatal(err)
	}
	b := []byte("late")
	if _, err := st.PutBlob("s", "", sum(b), bytes.NewReader(b)); !errors.Is(err, errNotFound) {
		t.Errorf("blob: got %v", err)
	}
	if err := st.PutPart(upload{site: "s", owner: "o", hash: sum(b), size: 4}, 1, bytes.NewReader(b)); !errors.Is(err, errNotFound) {
		t.Errorf("part: got %v", err)
	}
	if _, _, err := st.Deploy("s", nil, "", nil); !errors.Is(err, errNotFound) {
		t.Errorf("deploy: got %v", err)
	}
	if st.HasBlob("s", sum(b)) {
		t.Error("the blob was stored anyway")
	}
}
