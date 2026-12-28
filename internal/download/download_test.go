package download

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// timeoutError stands in for the timeout errors the network stack returns:
// isRetryable keys off the Timeout() bool method, not a concrete type.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// setRetryDelay shortens the pause between download attempts for the duration
// of a test and restores the production value afterwards, so retrying tests
// stay fast without weakening the policy under test.
func setRetryDelay(t *testing.T, d time.Duration) {
	t.Helper()
	original := retryDelay
	retryDelay = d
	t.Cleanup(func() { retryDelay = original })
}

// TestGetContentLengthHeadHostileServer verifies that GetContentLength falls
// back to GET when the server rejects HEAD with a non-200 status (e.g. 405)
// instead of erroring out. Regression test: previously only a network-level
// error from client.Head triggered the GET fallback, so a 405 HEAD response
// caused an immediate failure even though GET would succeed.
func TestGetContentLengthHeadHostileServer(t *testing.T) {
	const body = "hello world" // 11 bytes

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			// Server that does not support HEAD.
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodGet:
			w.Header().Set("Content-Length", "11")
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	length, err := GetContentLength(srv.URL)
	if err != nil {
		t.Fatalf("expected GET fallback to succeed, got error: %v", err)
	}
	if length != uint64(len(body)) {
		t.Fatalf("expected length %d, got %d", len(body), length)
	}
}

// TestGetContentLengthHeadSupported verifies the normal path: a server that
// supports HEAD returns the length directly without a GET fallback.
func TestGetContentLengthHeadSupported(t *testing.T) {
	const body = "0123456789" // 10 bytes

	var gotHead bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			gotHead = true
			w.Header().Set("Content-Length", "10")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	length, err := GetContentLength(srv.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if length != uint64(len(body)) {
		t.Fatalf("expected length %d, got %d", len(body), length)
	}
	if !gotHead {
		t.Fatalf("expected HEAD to be used")
	}
}

// TestIsRetryableWrappedHTTPError pins the retry classification: only
// transient failures are worth another attempt. Issue #232 was the wrapper
// half of it (a %w-wrapped 403 from a dead session retried 3x with 5s
// delays); the status half is that 408/429/5xx *are* transient while other
// 4xx are not, and a local filesystem error (bad path, permissions) never
// heals by asking again.
func TestIsRetryableWrappedHTTPError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped http error", fmt.Errorf("failed to get content length: %w", &httpError{statusCode: 403, message: "HTTP 403"}), false},
		{"bare http error", &httpError{statusCode: 404, message: "HTTP 404"}, false},
		{"wrapped 404", fmt.Errorf("failed to get content length: %w", &httpError{statusCode: 404, message: "HTTP 404"}), false},
		{"408 request timeout", &httpError{statusCode: 408, message: "HTTP 408"}, true},
		{"429 too many requests", &httpError{statusCode: 429, message: "HTTP 429"}, true},
		{"500 internal server error", &httpError{statusCode: 500, message: "HTTP 500"}, true},
		{"503 service unavailable", &httpError{statusCode: 503, message: "HTTP 503"}, true},
		{"wrapped 503", fmt.Errorf("failed to get content length: %w", &httpError{statusCode: 503, message: "HTTP 503"}), true},
		{"permission denied", &os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}, false},
		{"wrapped permission denied", fmt.Errorf("failed to open file: %w", &os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}), false},
		{"timeout", timeoutError{}, true},
		{"network error stays retryable", errors.New("dial tcp: lookup failed"), true},
	}
	for _, tc := range cases {
		if got := isRetryable(tc.err); got != tc.want {
			t.Errorf("%s: isRetryable() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDownloadFileNoRetryOnHTTPError proves the retry spam is gone end to
// end: a server that answers 404 to HEAD and GET must produce at most one
// attempt (1 HEAD + 1 GET fallback), not 3 attempts (6 requests, ~10s sleep).
func TestDownloadFileNoRetryOnHTTPError(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err := DownloadFile(srv.URL, filepath.Join(t.TempDir(), "f"), "f", 0)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if requests > 2 {
		t.Errorf("requests = %d, want at most 2 (no retries on HTTP 404)", requests)
	}
}

// TestDownloadFileRetriesTransient500 is the other half of the classifier
// fix: a server that answers 500 once and then serves the body must be
// retried, and the retried attempt must land the full body on disk.
func TestDownloadFileRetriesTransient500(t *testing.T) {
	const body = "hello world" // 11 bytes

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		if gets.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	setRetryDelay(t, time.Millisecond)

	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFile(srv.URL, path, "f", uint64(len(body))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("GET count = %d, want 2 (one 500, one success)", n)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != body {
		t.Errorf("file content = %q, want %q", got, body)
	}
}

// TestDownloadFileRestartsAfter416 covers a stale partial file: the CDN
// refuses the resume range with 416, so the downloader must throw the partial
// away and restart from byte 0. The restart is not a retry, so it must not
// spend the retry delay (hence the hour-long delay here: sleeping would hang
// the test rather than merely fail it).
func TestDownloadFileRestartsAfter416(t *testing.T) {
	const body = "HELLO" // 5 bytes

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		if gets.Add(1) == 1 && r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	setRetryDelay(t, time.Hour)

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("HEL"), 0644); err != nil {
		t.Fatalf("cannot prewrite partial file: %v", err)
	}

	if err := DownloadFile(srv.URL, path, "f", uint64(len(body))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("GET count = %d, want 2 (ranged 416, then full restart)", n)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != body {
		t.Errorf("file content = %q, want %q", got, body)
	}
}

// TestDownloadFileNoRetryOn416FreshFile is the 416 case with nothing on disk:
// there is no stale range to discard, so the 416 is a plain failure and must
// not spin through the retry budget.
func TestDownloadFileNoRetryOn416FreshFile(t *testing.T) {
	const body = "HELLO" // 5 bytes

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer srv.Close()

	setRetryDelay(t, time.Millisecond)

	err := DownloadFile(srv.URL, filepath.Join(t.TempDir(), "f"), "f", uint64(len(body)))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("GET count = %d, want 1 (no retries on a fresh 416)", n)
	}
}
