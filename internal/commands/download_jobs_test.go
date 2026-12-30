package commands

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// queueServer serves fixed payloads per path, sleeps inside GET to make
// overlap observable, and tracks the maximum number of simultaneous
// in-flight GETs. One path (/missing) always answers 404.
type queueServer struct {
	srv        *httptest.Server
	payload    []byte
	inFlight   int32
	maxInFlt   int32
	slowMillis int
}

func newQueueServer(t *testing.T, slowMillis int) *queueServer {
	t.Helper()
	qs := &queueServer{payload: bytes.Repeat([]byte("P"), 1024), slowMillis: slowMillis}
	qs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		cur := atomic.AddInt32(&qs.inFlight, 1)
		for {
			old := atomic.LoadInt32(&qs.maxInFlt)
			if cur <= old || atomic.CompareAndSwapInt32(&qs.maxInFlt, old, cur) {
				break
			}
		}
		time.Sleep(time.Duration(qs.slowMillis) * time.Millisecond)
		atomic.AddInt32(&qs.inFlight, -1)
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(qs.payload))
	}))
	t.Cleanup(qs.srv.Close)
	return qs
}

func (qs *queueServer) job(dir, name, path string) downloadJob {
	return downloadJob{
		url:      qs.srv.URL + path,
		path:     filepath.Join(dir, name),
		filename: name,
		product:  "Product",
		fileSize: uint64(len(qs.payload)),
	}
}

// TestRunDownloadJobsParallel pins P1: files download through a bounded
// worker pool (peak in-flight <= Concurrency, and actually > 1), and every
// file lands byte-exact.
func TestRunDownloadJobsParallel(t *testing.T) {
	qs := newQueueServer(t, 80)
	dir := t.TempDir()

	var jobs []downloadJob
	for i := 0; i < 6; i++ {
		jobs = append(jobs, qs.job(dir, fmt.Sprintf("f%d.bin", i), "/f"))
	}

	if err := runDownloadJobs(jobs, DownloadOptions{Concurrency: 3, Chunked: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for i := 0; i < 6; i++ {
		got, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("f%d.bin", i)))
		if err != nil || !bytes.Equal(got, qs.payload) {
			t.Fatalf("file f%d.bin missing or corrupt (err=%v)", i, err)
		}
	}
	if m := atomic.LoadInt32(&qs.maxInFlt); m > 3 {
		t.Errorf("peak in-flight = %d, want <= 3 (concurrency budget)", m)
	}
	if m := atomic.LoadInt32(&qs.maxInFlt); m < 2 {
		t.Errorf("peak in-flight = %d, want >= 2 (downloads ran in parallel)", m)
	}
}

// TestRunDownloadJobsContinueOnError pins the abort-on-first-error removal:
// one permanently failing file must not prevent the others from completing,
// and the returned error must summarize exactly the failures.
func TestRunDownloadJobsContinueOnError(t *testing.T) {
	qs := newQueueServer(t, 10)
	dir := t.TempDir()

	jobs := []downloadJob{
		qs.job(dir, "a.bin", "/a"),
		qs.job(dir, "bad.bin", "/missing"),
		qs.job(dir, "b.bin", "/b"),
	}

	err := runDownloadJobs(jobs, DownloadOptions{Concurrency: 2})
	if err == nil {
		t.Fatal("expected aggregated error for the failed file")
	}
	if want := "1 file(s) failed"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to start with %q", err.Error(), want)
	}
	for _, name := range []string{"a.bin", "b.bin"} {
		got, rerr := os.ReadFile(filepath.Join(dir, name))
		if rerr != nil || !bytes.Equal(got, qs.payload) {
			t.Errorf("%s should still have downloaded (err=%v)", name, rerr)
		}
	}
}

// TestRunDownloadJobsSequentialKeepsBudget pins that Concurrency=1 leaves
// the classic one-file-at-a-time behavior intact.
func TestRunDownloadJobsSequentialKeepsBudget(t *testing.T) {
	qs := newQueueServer(t, 30)
	dir := t.TempDir()

	var jobs []downloadJob
	for i := 0; i < 3; i++ {
		jobs = append(jobs, qs.job(dir, fmt.Sprintf("s%d.bin", i), "/s"))
	}

	if err := runDownloadJobs(jobs, DownloadOptions{Concurrency: 1}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m := atomic.LoadInt32(&qs.maxInFlt); m > 1 {
		t.Errorf("peak in-flight = %d, want 1 with Concurrency=1", m)
	}
}

// TestRunDownloadJobsEmpty: nothing scheduled, nothing to report.
func TestRunDownloadJobsEmpty(t *testing.T) {
	if err := runDownloadJobs(nil, DownloadOptions{Concurrency: 4}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
