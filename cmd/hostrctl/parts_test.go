package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// A large file reaches the server intact however the connection behaves, and
// parts already there are not sent again.
func TestPutBlobInParts(t *testing.T) {
	retryDelay = time.Millisecond
	const size = 5 << 20 // the server's choice, deliberately not partsOver
	body := bytes.Repeat([]byte("hostrctl"), (2*size+800)/8)
	h := sha256.Sum256(body)
	hash := hex.EncodeToString(h[:])
	file := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	url := "/api/sites/s/blobs/" + hash

	for _, tc := range []struct {
		name     string
		have     []int64 // parts the server already holds
		failPart int     // answer the first PUT of any part with this status
		finish   []int   // statuses for successive POSTs; 0 stores the file and drops the connection
		sent     int     // parts that should be accepted in total
	}{
		{name: "clean", finish: []int{201}, sent: 3},
		{name: "resumed", have: []int64{1, 3}, finish: []int{201}, sent: 1},
		{name: "flaky", failPart: 502, finish: []int{503, 201}, sent: 3},
		{name: "answer lost", finish: []int{0, 409}, sent: 3},
		{name: "another run finished it", finish: []int{409}, sent: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make([]byte, len(body))
			for _, n := range tc.have {
				off := (n - 1) * size
				copy(got[off:], body[off:min(off+size, int64(len(body)))])
			}
			failed, sent, finished := false, 0, 0
			mux := http.NewServeMux()
			mux.HandleFunc("GET "+url+"/parts", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("size") != strconv.Itoa(len(body)) {
					t.Errorf("declared size %s", r.URL.Query().Get("size"))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"part_size": size, "received": tc.have})
			})
			mux.HandleFunc("PUT "+url+"/parts/{n}", func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if tc.failPart != 0 && !failed {
					failed = true
					w.WriteHeader(tc.failPart)
					return
				}
				if r.ContentLength != int64(len(b)) {
					t.Errorf("content length %d for %d bytes", r.ContentLength, len(b))
				}
				n, _ := strconv.Atoi(r.PathValue("n"))
				copy(got[(n-1)*size:], b)
				sent++
				w.WriteHeader(201)
			})
			mux.HandleFunc("POST "+url+"/parts", func(w http.ResponseWriter, r *http.Request) {
				status := tc.finish[finished]
				finished++
				if status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(status)
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			if err := putBlob(&client{server: ts.URL, http: ts.Client()}, "s", hash, file); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, body) {
				t.Fatal("server ended up with different bytes")
			}
			if sent != tc.sent || finished != len(tc.finish) {
				t.Fatalf("sent %d parts and finished %d times, want %d and %d", sent, finished, tc.sent, len(tc.finish))
			}
		})
	}

	t.Run("old server", func(t *testing.T) {
		var got []byte
		mux := http.NewServeMux()
		mux.HandleFunc("PUT "+url, func(w http.ResponseWriter, r *http.Request) {
			got, _ = io.ReadAll(r.Body)
			w.WriteHeader(201)
		})
		ts := httptest.NewServer(mux)
		defer ts.Close()
		if err := putBlob(&client{server: ts.URL, http: ts.Client()}, "s", hash, file); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) {
			t.Fatal("whole-file fallback sent different bytes")
		}
	})

	for _, status := range []int{http.StatusRequestEntityTooLarge, http.StatusInsufficientStorage} {
		t.Run(fmt.Sprint("refused with ", status), func(t *testing.T) {
			calls := 0
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				http.Error(w, `{"error":"no"}`, status)
			}))
			defer ts.Close()
			if err := putBlob(&client{server: ts.URL, http: ts.Client()}, "s", hash, file); err == nil || calls != 1 {
				t.Fatalf("a refusal should end it at once: err=%v after %d calls", err, calls)
			}
		})
	}
}
