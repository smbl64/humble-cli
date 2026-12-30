package download

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testOpts keeps the watchdog generous for e2e tests (those that exercise
// it set their own).
func testOpts() Options {
	o := DefaultOptions()
	o.Chunked = false // these tests pin the single-stream/retry path
	o.Quiet = true
	return o
}

// TestRetryTransientThenSucceed pins the P5 upgrade: a 503 answer (with
// Retry-After) is retried with backoff instead of killing the file, while
// the backoff honors the server's requested delay.
func TestRetryTransientThenSucceed(t *testing.T) {
	data := []byte("payload after a flaky CDN")
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)

	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFileWithOptions(srv.URL, path, "f", uint64(len(data)), testOpts()); err != nil {
		t.Fatalf("503 should retry and recover, got: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch after retry")
	}
	if len(delays) != 1 {
		t.Fatalf("backoff sleeps = %v, want exactly one", delays)
	}
	if delays[0] != 3*time.Second {
		t.Errorf("backoff = %v, want the server's Retry-After of 3s exactly", delays[0])
	}
	if h := atomic.LoadInt32(&hits); h != 2 {
		t.Errorf("attempts = %d, want 2", h)
	}
}

// TestPermanentHTTPErrorSingleAttemptWithSize: with the API-declared size
// available (the CLI's normal case) there is no HEAD round-trip, and a 404
// still fails fast on one attempt — the issue #232 contract.
func TestPermanentHTTPErrorSingleAttemptWithSize(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	path := filepath.Join(t.TempDir(), "f")
	err := DownloadFileWithOptions(srv.URL, path, "f", 100, testOpts())
	if err == nil {
		t.Fatal("expected error")
	}
	if h := atomic.LoadInt32(&hits); h != 1 {
		t.Errorf("requests = %d, want 1 (no retry, no metadata probe when size is known)", h)
	}
	if len(delays) != 0 {
		t.Errorf("unexpected backoff on a permanent error: %v", delays)
	}
}

// TestTruncatedStreamRetriedAndResumed pins P4c: EOF before the declared
// byte count used to be reported as success; now it is retried and the
// retry resumes with a Range request.
func TestTruncatedStreamRetriedAndResumed(t *testing.T) {
	data := bytes.Repeat([]byte("T"), 50)
	var hits int32
	var mu sync.Mutex
	var resumeRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n == 1 {
			// Lie: declare 50 bytes, deliver 20, then hang up.
			w.Header().Set("Content-Length", "50")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data[:20])
			w.(http.Flusher).Flush()
			return
		}
		mu.Lock()
		resumeRange = r.Header.Get("Range")
		mu.Unlock()
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)

	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFileWithOptions(srv.URL, path, "f", 50, testOpts()); err != nil {
		t.Fatalf("truncated transfer should resume and finish, got: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatalf("file is %d bytes, want %d (truncation must not be silent)", len(got), len(data))
	}
	mu.Lock()
	rr := resumeRange
	mu.Unlock()
	if rr != "bytes=20-" {
		t.Errorf("resume Range = %q, want bytes=20-", rr)
	}
}

// TestStalledStreamAbortsAndResumes pins B5 + P5: a connection that sends
// headers and some bytes then goes silent is aborted by the no-progress
// watchdog and resumed from the partial file, instead of hanging forever.
func TestStalledStreamAbortsAndResumes(t *testing.T) {
	data := bytes.Repeat([]byte("S"), 60)
	var hits int32
	var mu sync.Mutex
	var resumeRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n == 1 {
			w.Header().Set("Content-Length", "60")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data[:10])
			w.(http.Flusher).Flush()
			// Then stop sending anything: only the watchdog saves us.
			<-r.Context().Done()
			return
		}
		mu.Lock()
		resumeRange = r.Header.Get("Range")
		mu.Unlock()
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)

	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	opts := testOpts()
	opts.StallTimeout = 300 * time.Millisecond

	start := time.Now()
	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFileWithOptions(srv.URL, path, "f", 60, opts); err != nil {
		t.Fatalf("stalled stream should abort and resume, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Errorf("stall detection took %v, watchdog is not working", elapsed)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatalf("file is %d bytes, want %d", len(got), len(data))
	}
	mu.Lock()
	rr := resumeRange
	mu.Unlock()
	if rr != "bytes=10-" {
		t.Errorf("resume Range = %q, want bytes=10-", rr)
	}
}

// TestNoProgressWhenAlreadyComplete preserves the "Nothing to do" short
// circuit: a fully downloaded file is never re-requested.
func TestNoProgressWhenAlreadyComplete(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader([]byte("abc")))
	}))
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := DownloadFileWithOptions(srv.URL, path, "f", 3, testOpts()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h := atomic.LoadInt32(&hits); h != 0 {
		t.Errorf("requests = %d, want 0 (file already complete)", h)
	}
}

// TestSharedClientReusesConnections pins P3: consecutive downloads through
// the shared client ride one keep-alive connection instead of paying a new
// TCP handshake per file (the old code built a fresh http.Client per call).
func TestSharedClientReusesConnections(t *testing.T) {
	var newConns int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(bytes.Repeat([]byte("k"), 4096)))
	}))
	// ConnState must be installed before the server starts, or the write
	// races the accept loop.
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&newConns, 1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		path := filepath.Join(dir, fmt.Sprintf("f%d", i))
		if err := DownloadFileWithOptions(srv.URL, path, "f", 4096, testOpts()); err != nil {
			t.Fatalf("download %d: %v", i, err)
		}
	}
	if n := atomic.LoadInt32(&newConns); n != 1 {
		t.Errorf("new connections = %d, want 1 (keep-alive must be reused across files)", n)
	}
}

// Test416RetriesWithinRun pins P5: a stale partial (416) is deleted AND
// restarted inside the same invocation instead of erroring out.
func Test416RetriesWithinRun(t *testing.T) {
	data := []byte("brand new content")
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n == 1 {
			// The server rejects our resume Range: partial file is invalid.
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)

	var delays []time.Duration
	restore := swapSleep(&delays)
	defer restore()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("stale partial"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := DownloadFileWithOptions(srv.URL, path, "f", uint64(len(data)), testOpts()); err != nil {
		t.Fatalf("416 should restart the file in-run, got: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatalf("file = %q, want the fresh full content", got)
	}
	if h := atomic.LoadInt32(&hits); h != 2 {
		t.Errorf("attempts = %d, want 2 (delete partial, retry from zero)", h)
	}
}

// TestSemaphoreBounded pins the connection budget primitive used by the
// parallel queue and chunked mode.
func TestSemaphoreBounded(t *testing.T) {
	sem := NewSemaphore(2)
	sem.Acquire()
	sem.Acquire()
	if sem.TryAcquire() {
		t.Fatal("TryAcquire succeeded beyond capacity")
	}
	sem.Release()
	if !sem.TryAcquire() {
		t.Fatal("TryAcquire failed after Release")
	}
	sem.Release()

	// Many acquirers never exceed the capacity.
	var inFlight, maxSeen int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem.Acquire()
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				old := atomic.LoadInt32(&maxSeen)
				if cur <= old || atomic.CompareAndSwapInt32(&maxSeen, old, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			sem.Release()
		}()
	}
	wg.Wait()
	if m := atomic.LoadInt32(&maxSeen); m > 2 {
		t.Errorf("max in-flight = %d, want <= 2", m)
	}
}
