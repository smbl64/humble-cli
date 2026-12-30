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

	"github.com/smbl64/humble-cli/v2/internal/download"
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

// TestRunDownloadJobsDeadSessionAborts pins the #232 spirit on the
// download path: a 401/403 from a file URL means the session is dead, so
// the queue must skip the remaining files instead of hammering them, and
// the aggregated error must still classify as a dead session (error chain
// preserved through the aggregation).
func TestRunDownloadJobsDeadSessionAborts(t *testing.T) {
	var okHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		default:
			atomic.AddInt32(&okHits, 1)
			_, _ = w.Write([]byte("data"))
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()

	jobs := []downloadJob{
		{url: srv.URL + "/forbidden", path: filepath.Join(dir, "a.bin"), filename: "a.bin", product: "P"},
		{url: srv.URL + "/ok1", path: filepath.Join(dir, "b.bin"), filename: "b.bin", fileSize: 4},
		{url: srv.URL + "/ok2", path: filepath.Join(dir, "c.bin"), filename: "c.bin", fileSize: 4},
	}

	err := runDownloadJobs(jobs, DownloadOptions{Concurrency: 1})
	if err == nil {
		t.Fatal("expected error for the 403 file")
	}
	if !download.IsDeadSession(err) {
		t.Errorf("aggregated error must classify as dead session, got %v", err)
	}
	if h := atomic.LoadInt32(&okHits); h != 0 {
		t.Errorf("after a 403 the queue fetched %d more files, want 0", h)
	}
}

// TestRunDownloadJobsKeepsErrorChain pins the smaller guarantee for
// non-auth failures: they keep aggregating and reporting per file, and the
// joined error still unwraps to the HTTP error of the failed file.
func TestRunDownloadJobsKeepsErrorChain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("data"))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()

	jobs := []downloadJob{
		{url: srv.URL + "/gone", path: filepath.Join(dir, "a.bin"), filename: "a.bin", product: "Prod", fileSize: 4},
		{url: srv.URL + "/ok", path: filepath.Join(dir, "b.bin"), filename: "b.bin", fileSize: 4},
	}

	err := runDownloadJobs(jobs, DownloadOptions{Concurrency: 2})
	if err == nil {
		t.Fatal("expected aggregated error")
	}
	if !strings.Contains(err.Error(), "1 file(s) failed") || !strings.Contains(err.Error(), "Prod (a.bin)") {
		t.Errorf("aggregated report changed shape: %v", err)
	}
	if download.IsDeadSession(err) {
		t.Errorf("404 must not classify as dead session: %v", err)
	}
	if status, ok := download.HTTPStatus(err); !ok || status != http.StatusNotFound {
		t.Errorf("error chain lost the HTTP status: status=%d ok=%v err=%v", status, ok, err)
	}
}
