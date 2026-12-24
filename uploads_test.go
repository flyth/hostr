package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Multipart uploads. What matters is that sending a file in pieces buys nothing
// that sending it whole would not: the same size limit, the same hash check,
// the same tenancy gate — and that abandoned pieces do not stay on disk.

func partsURL(site string, body []byte, part int) string {
	p := "/api/sites/" + site + "/blobs/" + sum(body) + "/parts"
	if part != 0 {
		p += fmt.Sprintf("/%d", part)
	}
	return fmt.Sprintf("%s?size=%d", p, len(body))
}

func uploadsOnDisk(t *testing.T, s *Server, site string) int {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(s.storage.siteDir(site), "uploads"))
	return len(entries)
}

func TestMultipartUpload(t *testing.T) {
	s, ts := newTestServer(t)
	s.cfg.MaxUpload = 2*partSize + 100
	alice := tenant(t, s, ts, "alice")
	bob := tenant(t, s, ts, "bob")
	id := newSite(t, alice, "big", "big.test")

	body := bytes.Repeat([]byte("0123456789abcdef"), 2*partSize/16)
	body = append(body, "the tail"...)
	p1, p2, p3 := body[:partSize], body[partSize:2*partSize], body[2*partSize:]

	var st struct {
		PartSize int64 `json:"part_size"`
		Parts    int64
		Received []int64
	}
	expect := func(who *api, want string) {
		t.Helper()
		st.Received = nil
		if code := who.call("GET", partsURL(id, body, 0), nil, &st); code != 200 {
			t.Fatalf("list parts: got %d", code)
		}
		if got := fmt.Sprint(st.Received); got != want {
			t.Fatalf("received parts: got %s, want %s", got, want)
		}
	}
	send := func(who *api, part int, b []byte, want int) {
		t.Helper()
		if code := who.call("PUT", partsURL(id, body, part), b, nil); code != want {
			t.Fatalf("part %d: got %d, want %d", part, code, want)
		}
	}
	finish := func(who *api, want int) {
		t.Helper()
		if code := who.call("POST", partsURL(id, body, 0), nil, nil); code != want {
			t.Fatalf("finish: got %d, want %d", code, want)
		}
	}

	expect(alice, "[]")
	if st.PartSize != partSize || st.Parts != 3 {
		t.Fatalf("got %d parts of %d", st.Parts, st.PartSize)
	}

	// Every part has exactly one valid length, and one valid range of numbers.
	send(alice, 3, append(bytes.Clone(p3), 'x'), 400)
	send(alice, 3, p3[1:], 400)
	send(alice, 4, p3, 400)
	send(alice, -1, p3, 400)
	expect(alice, "[]")

	// Out of order, and incomplete until the last one lands.
	send(alice, 3, p3, 201)
	send(alice, 1, p1, 201)
	expect(alice, "[1 3]")
	finish(alice, 409)

	// Another token — even the same person's — sees none of it and cannot
	// finish, spoil or abandon it. A stranger does not even see the site.
	_, secret, err := s.db.CreateToken(alice.user, "agent", id, []string{"docs"})
	if err != nil {
		t.Fatal(err)
	}
	agent := &api{t: t, base: ts.URL, token: secret}
	expect(agent, "[]")
	send(agent, 2, p2, 201)
	finish(agent, 409)
	agent.call("DELETE", partsURL(id, body, 0), nil, nil)
	expect(alice, "[1 3]")
	send(bob, 2, p2, 404)
	finish(bob, 404)

	send(alice, 2, p2, 201)
	send(alice, 2, p2, 201) // a retry of something that did arrive
	finish(alice, 201)
	got, err := os.ReadFile(s.storage.blobPath(id, sum(body)))
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("assembled blob differs from what was sent (%v)", err)
	}
	if n := uploadsOnDisk(t, s, id); n != 0 {
		t.Fatalf("%d uploads left behind after finishing", n)
	}
	finish(alice, 409)

	// And it deploys like any other blob.
	if code := alice.call("PATCH", "/api/sites/"+id+"/files", map[string]any{
		"set": map[string]FileEntry{"big.bin": {Hash: sum(body)}},
	}, nil); code != 200 {
		t.Fatalf("publish: got %d", code)
	}
}

func TestMultipartHonoursTheSizeLimit(t *testing.T) {
	s, ts := newTestServer(t) // 1 MiB limit
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "big", "big.test")
	base := "/api/sites/" + id + "/blobs/" + strings.Repeat("a", 64) + "/parts"

	for _, c := range []struct {
		size string
		want int
	}{
		{"?size=1048577", 413},
		{"?size=9223372036854775807", 413},
		{"?size=0", 400}, {"?size=-1", 400}, {"?size=x", 400}, {"", 400},
	} {
		for _, call := range [][2]string{{"GET", ""}, {"PUT", "/1"}, {"POST", ""}, {"DELETE", ""}} {
			if code := alice.call(call[0], base+call[1]+c.size, []byte("x"), nil); code != c.want {
				t.Errorf("%s %q: got %d, want %d", call[0], c.size, code, c.want)
			}
		}
	}
	// Declaring a small file and sending a large one does not help either: the
	// server stops reading instead of spooling it all and then objecting.
	big := &endless{}
	req, err := http.NewRequest("PUT", ts.URL+base+"/1?size=10", big)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "admin.test"
	req.Header.Set("Authorization", "Bearer "+alice.token)
	if resp, err := http.DefaultClient.Do(req); err == nil { // or the connection was cut, which is as good
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("oversized part: got %d, want 400", resp.StatusCode)
		}
	}
	if n := big.sent.Load(); n > 32<<20 {
		t.Errorf("server read %d bytes of a 10 byte part", n)
	}
}

// endless is a 64 MiB body that counts how much of it was taken.
type endless struct{ sent atomic.Int64 }

func (e *endless) Read(p []byte) (int, error) {
	if e.sent.Load() >= 64<<20 {
		return 0, io.EOF
	}
	e.sent.Add(int64(len(p)))
	return len(p), nil
}

// A sender that goes quiet is cut off rather than holding its connection open,
// and with it a share of the account's storage.
func TestStalledUploadTimesOut(t *testing.T) {
	defer func(d time.Duration) { partTimeout = d }(partTimeout)
	partTimeout = 200 * time.Millisecond
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "big", "big.test")

	body := []byte("8 bytes!")
	for _, url := range []string{partsURL(id, body, 1), "/api/sites/" + id + "/blobs/" + sum(body)} {
		conn, err := net.Dial("tcp", ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: admin.test\r\nAuthorization: Bearer %s\r\nContent-Length: 8\r\n\r\nhalf",
			url, alice.token)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("%s: got %d, want 408", url, resp.StatusCode)
		}
	}
}

func TestMultipartRejectsContentThatIsNotTheHash(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "big", "big.test")
	body := []byte("promised")

	alice.call("PUT", partsURL(id, body, 1), []byte("tampered"), nil)
	if code := alice.call("POST", partsURL(id, body, 0), nil, nil); code != 400 {
		t.Fatalf("finish with the wrong bytes: got %d, want 400", code)
	}
	if s.storage.HasBlob(id, sum(body)) {
		t.Fatal("unverified content became a blob")
	}
	if n := uploadsOnDisk(t, s, id); n != 0 {
		t.Fatal("parts that can never verify were kept")
	}
	// Starting over works.
	alice.call("PUT", partsURL(id, body, 1), body, nil)
	if code := alice.call("POST", partsURL(id, body, 0), nil, nil); code != 201 {
		t.Fatalf("second attempt: got %d, want 201", code)
	}
}

func TestUnfinishedUploadsAreCappedAndExpire(t *testing.T) {
	s, ts := newTestServer(t)
	alice := tenant(t, s, ts, "alice")
	id := newSite(t, alice, "big", "big.test")

	// The cap holds against parallel requests, and only refuses new uploads.
	var wg sync.WaitGroup
	for i := range maxUploads + 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := fmt.Appendf(nil, "file %d", i)
			alice.call("PUT", partsURL(id, b, 1), b, nil)
		}()
	}
	wg.Wait()
	if n := uploadsOnDisk(t, s, id); n != maxUploads {
		t.Fatalf("%d unfinished uploads, want %d", n, maxUploads)
	}
	if n := s.storage.held(id); n < maxUploads*fileOverhead {
		t.Fatalf("%d unfinished uploads count for only %d bytes", maxUploads, n)
	}
	extra := []byte("one more")
	if code := alice.call("PUT", partsURL(id, extra, 1), extra, nil); code != 429 {
		t.Fatalf("over the cap: got %d, want 429", code)
	}
	// One credential filling its allowance is no one else's problem.
	_, secret, err := s.db.CreateToken(alice.user, "agent", id, []string{"docs"})
	if err != nil {
		t.Fatal(err)
	}
	agent := &api{t: t, base: ts.URL, token: secret}
	if code := agent.call("PUT", partsURL(id, extra, 1), extra, nil); code != 201 {
		t.Fatalf("another token: got %d, want 201", code)
	}
	agent.call("DELETE", partsURL(id, extra, 0), nil, nil)

	// Only idle ones are swept, along with temporaries a crash left behind.
	dir := filepath.Join(s.storage.siteDir(id), "uploads")
	entries, _ := os.ReadDir(dir)
	blob := put(t, alice, id, []byte("kept"))
	orphan := filepath.Join(filepath.Dir(s.storage.blobPath(id, blob.Hash)), ".upload-123")
	if err := os.WriteFile(orphan, []byte("half a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-uploadTTL - time.Minute)
	for _, p := range []string{filepath.Join(dir, entries[0].Name()), orphan, s.storage.blobPath(id, blob.Hash)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.storage.SweepUploads(time.Now()); n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	if n := uploadsOnDisk(t, s, id); n != maxUploads-1 {
		t.Fatalf("%d uploads after the sweep, want %d", n, maxUploads-1)
	}
	if !s.storage.HasBlob(id, blob.Hash) {
		t.Fatal("the sweep took a finished blob")
	}
}
