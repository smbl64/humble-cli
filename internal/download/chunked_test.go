package download

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// rangeServer serves `data` honoring Range requests (via http.ServeContent)
// and records the Range header of every GET.
type rangeServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	ranges []string // Range headers seen (empty string = no Range)
}

func newRangeServer(t *testing.T, data []byte) *rangeServer {
	t.Helper()
	rs := &rangeServer{}
	rs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.ranges = append(rs.ranges, r.Header.Get("Range"))
		rs.mu.Unlock()
		http.ServeContent(w, r, "file", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

func (rs *rangeServer) url() string { return rs.srv.URL }

func (rs *rangeServer) seenRanges() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.ranges...)
}

// chunkOpts are chunked-mode options small enough for test payloads.
func chunkOpts(chunkSize uint64) Options {
	o := DefaultOptions()
	o.Chunked = true
	o.ChunkThreshold = 1 // every test file is "large"
	o.ChunkSize = chunkSize
	o.StallTimeout = 5 * time.Second
	o.Quiet = true
	return o
}

func TestPlanChunks(t *testing.T) {
	cases := []struct {
		size, chunkSize, existing uint64
		want                      [][2]uint64
	}{
		{10, 3, 0, [][2]uint64{{0, 2}, {3, 5}, {6, 8}, {9, 9}}},
		{9, 3, 0, [][2]uint64{{0, 2}, {3, 5}, {6, 8}}},
		// existing prefix: fully covered chunks skipped, boundary clamped
		{10, 3, 4, [][2]uint64{{4, 5}, {6, 8}, {9, 9}}},
		{10, 3, 6, [][2]uint64{{6, 8}, {9, 9}}},
		{10, 3, 10, nil},
		{5, 10, 2, [][2]uint64{{2, 4}}},
	}
	for _, tc := range cases {
		got := planChunks(tc.size, tc.chunkSize, tc.existing)
		if len(got) != len(tc.want) {
			t.Errorf("planChunks(%d,%d,%d) = %v, want %v", tc.size, tc.chunkSize, tc.existing, got, tc.want)
			continue
		}
		for i := range got {
			if got[i].start != tc.want[i][0] || got[i].end != tc.want[i][1] {
				t.Errorf("planChunks(%d,%d,%d) = %v, want %v", tc.size, tc.chunkSize, tc.existing, got, tc.want)
				break
			}
		}
	}
}

func TestRangeSetPrefix(t *testing.T) {
	r := &rangeSet{}
	r.add(0, 9)
	if p := r.prefix(); p != 10 {
		t.Fatalf("prefix = %d, want 10", p)
	}
	r.add(20, 29)
	if p := r.prefix(); p != 10 {
		t.Fatalf("prefix with gap = %d, want 10 (gap at 10-19)", p)
	}
	r.add(10, 19)
	if p := r.prefix(); p != 30 {
		t.Fatalf("prefix after gap filled = %d, want 30", p)
	}
	// overlapping merge
	r.add(25, 34)
	if p := r.prefix(); p != 35 {
		t.Fatalf("prefix after merge = %d, want 35", p)
	}
}

func TestChunkedDownloadAllChunks(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefghij"), 2000) // 20000 bytes
	rs := newRangeServer(t, data)

	path := filepath.Join(t.TempDir(), "out.bin")
	err := DownloadFileWithOptions(rs.url(), path, "out.bin", uint64(len(data)), chunkOpts(7000))
	if err != nil {
		t.Fatalf("chunked download failed: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("file content mismatch: got %d bytes, want %d", len(got), len(data))
	}

	// probe + one GET per chunk (20000/7000 -> 3 chunks)
	ranges := rs.seenRanges()
	if len(ranges) < 4 {
		t.Fatalf("requests = %d, want at least 4 (probe + 3 chunks): %v", len(ranges), ranges)
	}
	var sawProbe, sawChunk bool
	for _, rg := range ranges {
		if rg == "bytes=0-0" {
			sawProbe = true
		}
		if strings.HasPrefix(rg, "bytes=7000-") {
			sawChunk = true
		}
	}
	if !sawProbe || !sawChunk {
		t.Errorf("missing probe or chunk request in %v", ranges)
	}
}

func TestChunkedConcurrentChunksUnderSemaphore(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 3000) // 30000 bytes
	rs := newRangeServer(t, data)

	opts := chunkOpts(5000) // 6 chunks
	opts.Sem = NewSemaphore(4)

	path := filepath.Join(t.TempDir(), "out.bin")
	if err := DownloadFileWithOptions(rs.url(), path, "out.bin", uint64(len(data)), opts); err != nil {
		t.Fatalf("chunked download with semaphore failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch with concurrent chunks")
	}
	if ranges := rs.seenRanges(); len(ranges) < 7 { // probe + 6 chunks
		t.Errorf("requests = %d, want >= 7", len(ranges))
	}
}

func TestChunkedFallsBackWhenChunkAnsweredWith200(t *testing.T) {
	// Server honors the probe (206 for bytes=0-0) but answers every other
	// range with a full 200: chunked mode must bail out, roll back to the
	// verified prefix, and complete via the single-stream path.
	data := bytes.Repeat([]byte("Q"), 5000)
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/5000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:1])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data) // 200 + full body: Range ignored
	}))
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "out.bin")
	err := DownloadFileWithOptions(srv.URL, path, "out.bin", uint64(len(data)), chunkOpts(1500))
	if err != nil {
		t.Fatalf("expected successful fallback to single stream, got: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("fallback corrupted the file: %d bytes, want %d", len(got), len(data))
	}
}

func TestChunkedSkippedWhenProbeRefused(t *testing.T) {
	// Range not supported at all: probe gets a 200, chunking never starts,
	// no chunk-range request is ever sent, and the file still lands.
	data := []byte("hello world, no ranges here")
	var ranges []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		// Ignore Range entirely: always a full 200.
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "out.bin")
	if err := DownloadFileWithOptions(srv.URL, path, "out.bin", uint64(len(data)), chunkOpts(10)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, rg := range ranges {
		if rg != "" && rg != "bytes=0-0" {
			t.Fatalf("chunk range %q requested although probe said unsupported", rg)
		}
	}
}

func TestChunkedResumeSkipsExistingPrefix(t *testing.T) {
	data := bytes.Repeat([]byte("RESUME"), 2000) // 12000 bytes
	rs := newRangeServer(t, data)

	path := filepath.Join(t.TempDir(), "out.bin")
	const existing = 9000
	if err := os.WriteFile(path, data[:existing], 0644); err != nil {
		t.Fatal(err)
	}

	if err := DownloadFileWithOptions(rs.url(), path, "out.bin", uint64(len(data)), chunkOpts(4000)); err != nil {
		t.Fatalf("chunked resume failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch after chunked resume")
	}
	for _, rg := range rs.seenRanges() {
		if rg == "bytes=0-0" {
			continue // probe
		}
		var start int
		if _, err := fmt.Sscanf(rg, "bytes=%d-", &start); err != nil {
			if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, new(int)); err != nil {
				t.Fatalf("unparsable Range header %q", rg)
			}
		}
		if start < existing {
			t.Errorf("chunk %q re-requests bytes below the existing prefix (%d)", rg, existing)
		}
	}
}

func TestChunkedPerChunkRetryOn503(t *testing.T) {
	data := bytes.Repeat([]byte("XYZWVUTSRQ"), 1500) // 15000 bytes
	var mu sync.Mutex
	failedOnce := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rg := r.Header.Get("Range")
		mu.Lock()
		fail := rg == "bytes=5000-9999" && !failedOnce[rg]
		if fail {
			failedOnce[rg] = true
		}
		mu.Unlock()
		if fail {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "file", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)

	// Skip real backoff sleeps but keep them observable.
	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	path := filepath.Join(t.TempDir(), "out.bin")
	if err := DownloadFileWithOptions(srv.URL, path, "out.bin", uint64(len(data)), chunkOpts(5000)); err != nil {
		t.Fatalf("chunk retry did not recover: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch after chunk retry")
	}
	if len(delays) == 0 {
		t.Error("expected the failed chunk to back off before retrying")
	}
}

// swapSleep replaces the package sleep with a recorder for the duration of
// a test.
func swapSleep(delays *[]time.Duration) func() {
	old := sleepFn
	sleepFn = func(d time.Duration) {
		*delays = append(*delays, d)
	}
	return func() { sleepFn = old }
}
