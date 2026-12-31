package download

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// flakyChunkServer serves `data` with Range support but truncates the body
// of any GET whose requested range starts at failFrom (returning a 206 with
// half the bytes then closing), and counts peak simultaneous in-flight
// GETs. mode flips between failing and clean at runtime.
type flakyChunkServer struct {
	srv      *httptest.Server
	failFrom int64
	mode     atomic.Bool // true = fail the target chunk
	inFlight int32
	maxInFlt int32
}

func (fs *flakyChunkServer) peak() int32 { return atomic.LoadInt32(&fs.maxInFlt) }

func newFlakyChunkServer(t *testing.T, data []byte, failFrom int64) *flakyChunkServer {
	t.Helper()
	fs := &flakyChunkServer{failFrom: failFrom}
	fs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := atomic.AddInt32(&fs.inFlight, 1)
		for {
			old := atomic.LoadInt32(&fs.maxInFlt)
			if cur <= old || atomic.CompareAndSwapInt32(&fs.maxInFlt, old, cur) {
				break
			}
		}
		defer atomic.AddInt32(&fs.inFlight, -1)

		rangeHdr := r.Header.Get("Range")
		if fs.mode.Load() && rangeHdr != "" && rangeHdr != "bytes=0-0" {
			var start, end int64
			if _, err := fmt.Sscanf(rangeHdr, "bytes=%d-%d", &start, &end); err == nil && start == fs.failFrom {
				half := (end - start + 1) / 2
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : start+half])
				return // early close: truncated chunk
			}
		}
		http.ServeContent(w, r, "file", time.Unix(0, 0), bytes.NewReader(data))
	}))
	t.Cleanup(fs.srv.Close)
	return fs
}

// TestChunkedRollbackToPrefixAndResume pins the chunk-failure contract: a
// truncated chunk aborts the chunked attempt, the file is rolled back to
// the verified contiguous prefix (no holes), and a second run resumes to a
// byte-exact file.
func TestChunkedRollbackToPrefixAndResume(t *testing.T) {
	const size = 4 << 20 // 4 MiB, 1 MiB chunks
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	fs := newFlakyChunkServer(t, data, 2<<20) // fail the [2MiB,3MiB) chunk
	path := filepath.Join(t.TempDir(), "out.bin")

	opts := chunkOpts(1 << 20)
	opts.MaxAttempts = 1 // no per-chunk retries; one chunked pass
	defer swapSleep(&[]time.Duration{})()

	fs.mode.Store(true)
	err := DownloadFileWithOptions(fs.srv.URL, path, "out.bin", size, opts)
	if err == nil {
		t.Fatal("expected failure from the truncated chunk")
	}
	fi, serr := os.Stat(path)
	if serr != nil {
		t.Fatalf("partial file missing after failure: %v", serr)
	}
	if fi.Size() != 2<<20 {
		t.Errorf("partial size = %d, want 2 MiB (verified prefix before the failed chunk)", fi.Size())
	}

	// Second pass: server healthy, resume must fetch only the missing tail.
	fs.mode.Store(false)
	if err := DownloadFileWithOptions(fs.srv.URL, path, "out.bin", size, opts); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		want := sha256.Sum256(data)
		have := sha256.Sum256(got)
		t.Errorf("resumed file corrupt: sha %x != %x", have, want)
	}
}

// TestChunkedChunksRunInParallel pins the fix for the dead chunk
// parallelism: when a file is chunked and the semaphore has spare capacity,
// chunk requests actually overlap (peak in-flight > 1) and stay within the
// budget.
func TestChunkedChunksRunInParallel(t *testing.T) {
	const size = 8 << 20 // 8 MiB, 1 MiB chunks
	data := bytes.Repeat([]byte("Z"), size)
	fs := newFlakyChunkServer(t, data, -1) // never fails

	path := filepath.Join(t.TempDir(), "out.bin")
	opts := chunkOpts(1 << 20)
	opts.Sem = NewSemaphore(4)

	// Slow the server slightly so overlap is measurable.
	original := fs.srv.Config.Handler
	fs.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		original.ServeHTTP(w, r)
	})

	if err := DownloadFileWithOptions(fs.srv.URL, path, "out.bin", size, opts); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, data) {
		t.Fatal("file corrupt")
	}
	if p := fs.peak(); p < 2 {
		t.Errorf("peak in-flight GETs = %d, want >= 2: range chunks must run concurrently when the budget is free", p)
	}
	if p := fs.peak(); p > 4 {
		t.Errorf("peak in-flight GETs = %d, want <= 4 (semaphore budget)", p)
	}
}

// rangeNotSatisfiableServer answers probes with 206 but every chunk-sized
// range with 416, counting how many times it had to answer 416.
type rangeNotSatisfiableServer struct {
	srv     *httptest.Server
	hits416 int32
}

func new416Server(t *testing.T, total int64) *rangeNotSatisfiableServer {
	t.Helper()
	rs := &rangeNotSatisfiableServer{}
	rs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHdr := r.Header.Get("Range")
		if rangeHdr == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", total))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0})
			return
		}
		atomic.AddInt32(&rs.hits416, 1)
		time.Sleep(10 * time.Millisecond) // keep every launched chunk in flight
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

// TestChunked416DeletesPartialAndRestarts pins that a 416 on a chunk is
// treated like the single-stream contract: the partial file is deleted
// (never retried against the same invalid range), and the outer retry
// starts the download fresh instead of asking for the invalid range again.
func TestChunked416DeletesPartialAndRestarts(t *testing.T) {
	const size = 4 << 20
	rs := new416Server(t, size)
	path := filepath.Join(t.TempDir(), "out.bin")
	if err := os.WriteFile(path, []byte("stale partial"), 0644); err != nil {
		t.Fatal(err)
	}

	opts := chunkOpts(2 << 20) // 4 MiB file, 2 MiB chunks: 2 chunk requests
	opts.MaxAttempts = 2
	defer swapSleep(&[]time.Duration{})()

	if err := DownloadFileWithOptions(rs.srv.URL, path, "out.bin", size, opts); err == nil {
		t.Fatal("expected 416 failure")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("partial file should be deleted after 416, stat err = %v", err)
	}
	// Each attempt launches 2 chunks, each answered 416 exactly once: the
	// inner chunk loop must NOT retry the invalid range internally (the
	// unfixed code would double this to 8 hits).
	if h := atomic.LoadInt32(&rs.hits416); h != 4 {
		t.Errorf("416 responses = %d, want 4 (2 chunks x 2 outer attempts, no inner retry)", h)
	}
}

// TestQuietSuppressesAllCompletionLines checks the Quiet contract from
// both sides: no per-file lines in quiet mode, and a completion line from
// the chunked path too when not quiet.
func TestQuietSuppressesAllCompletionLines(t *testing.T) {
	data := bytes.Repeat([]byte("Q"), 4<<20)
	rs := newRangeServer(t, data)
	opts := chunkOpts(1 << 20)

	// Capture via temp file, not an os.Pipe: parallel progress bars can
	// outrun a pipe's small buffer (Windows ~4 KiB) when nobody drains it
	// concurrently, which deadlocks the test.
	capture := func(run func()) string {
		old := os.Stdout
		f, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = f
		run()
		os.Stdout = old
		f.Close()
		b, rerr := os.ReadFile(f.Name())
		if rerr != nil {
			t.Fatal(rerr)
		}
		return string(b)
	}

	q := capture(func() {
		o := opts
		o.Quiet = true
		if err := DownloadFileWithOptions(rs.srv.URL, filepath.Join(t.TempDir(), "q.bin"), "q.bin", uint64(len(data)), o); err != nil {
			t.Error(err)
		}
	})
	if want := "Downloaded"; bytes.Contains([]byte(q), []byte(want)) {
		t.Errorf("quiet mode printed %q: %q", want, q)
	}

	v := capture(func() {
		o := opts
		o.Quiet = false
		if err := DownloadFileWithOptions(rs.srv.URL, filepath.Join(t.TempDir(), "v.bin"), "v.bin", uint64(len(data)), o); err != nil {
			t.Error(err)
		}
	})
	if want := "Downloaded v.bin"; !bytes.Contains([]byte(v), []byte(want)) {
		t.Errorf("non-quiet chunked download must print completion; got %q", v)
	}
}
