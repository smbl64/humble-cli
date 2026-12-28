package download

import (
	"crypto/md5"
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

// md5Hex is the hex MD5 digest of s, for building expected checksums in tests.
func md5Hex(s string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(s)))
}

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

	err := DownloadFile(srv.URL, filepath.Join(t.TempDir(), "f"), "f", "")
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
	if err := DownloadFile(srv.URL, path, "f", ""); err != nil {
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

	if err := DownloadFile(srv.URL, path, "f", ""); err != nil {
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

	err := DownloadFile(srv.URL, filepath.Join(t.TempDir(), "f"), "f", "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("GET count = %d, want 1 (no retries on a fresh 416)", n)
	}
}

// TestDownloadFileRangeIgnoredTruncatesPartial covers the resume-corruption
// case: we have 3 of 5 bytes and send Range: bytes=3-, but the CDN ignores the
// Range header and answers 200 with the full body. Appending to the partial
// would corrupt the file ("HELHELLO"); the downloader must recognize the 200,
// discard the partial, and end with the body exactly once.
func TestDownloadFileRangeIgnoredTruncatesPartial(t *testing.T) {
	const body = "HELLO" // 5 bytes

	var rangedGets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		if r.Header.Get("Range") != "" {
			rangedGets.Add(1)
		}
		// Always 200 with the full body, Range header ignored.
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("HEL"), 0644); err != nil {
		t.Fatalf("cannot prewrite partial file: %v", err)
	}

	if err := DownloadFile(srv.URL, path, "f", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rangedGets.Load() == 0 {
		t.Errorf("expected a ranged GET to be sent (resume attempt)")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != body {
		t.Errorf("file content = %q, want %q (partial must not be appended to)", got, body)
	}
}

// TestDownloadFileDetectsTruncatedBody covers a server that declares
// Content-Length: 10 but sends only 4 bytes before the connection dies. The
// download must not be reported as success: the short read is an error, and
// because it is transient it is retried through the full attempt budget.
func TestDownloadFileDetectsTruncatedBody(t *testing.T) {
	const declared = 10

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(declared))
			return
		}
		gets.Add(1)
		// Hijack the connection and send a truncated body: 4 bytes against a
		// declared length of 10, then a dead connection.
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("server does not support hijacking")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack failed: %v", err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nXXXX"))
		_ = conn.Close()
	}))
	defer srv.Close()

	setRetryDelay(t, time.Millisecond)

	err := DownloadFile(srv.URL, filepath.Join(t.TempDir(), "f"), "f", "")
	if err == nil {
		t.Fatal("expected error for truncated body, got nil")
	}
	if n := gets.Load(); n != retryCount {
		t.Errorf("GET count = %d, want %d (truncated body is retried)", n, retryCount)
	}
}

// TestDownloadFileMD5MismatchRetriesThenSucceeds covers the integrity check
// doing its job: the first body hashes to the wrong MD5, so the attempt fails
// and is retried; the second body is correct and the download succeeds.
func TestDownloadFileMD5MismatchRetriesThenSucceeds(t *testing.T) {
	const good = "good" // 4 bytes
	wantSum := md5Hex(good)

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(good)))
			return
		}
		body := "bad!"
		if gets.Add(1) == 2 {
			body = good
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(good)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	setRetryDelay(t, time.Millisecond)

	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFile(srv.URL, path, "f", wantSum); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("GET count = %d, want 2 (one MD5 mismatch, one success)", n)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != good {
		t.Errorf("file content = %q, want %q", got, good)
	}
}

// TestDownloadFileMD5MismatchRemovesFile is the exhausted-retry case: every
// body is corrupt, so the download fails and the corrupt file must not be left
// on disk (a later run would otherwise see a "complete" file and skip it).
func TestDownloadFileMD5MismatchRemovesFile(t *testing.T) {
	const bad = "bad!" // 4 bytes
	wantSum := md5Hex("good")

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(bad)))
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(bad)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(bad))
	}))
	defer srv.Close()

	setRetryDelay(t, time.Millisecond)

	path := filepath.Join(t.TempDir(), "f")
	if err := DownloadFile(srv.URL, path, "f", wantSum); err == nil {
		t.Fatal("expected error for persistent MD5 mismatch, got nil")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("corrupt file still exists after failed download (stat err = %v)", err)
	}
}

// TestDownloadFileAlreadyCompleteWrongMD5Redownloads covers a file that is
// the right length but wrong content (e.g. an interrupted run wrote garbage):
// the length check alone would call it done, so the MD5 check must reject it
// and trigger a full re-download.
func TestDownloadFileAlreadyCompleteWrongMD5Redownloads(t *testing.T) {
	const body = "HELLO" // 5 bytes
	wantSum := md5Hex(body)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("XXXXX"), 0644); err != nil {
		t.Fatalf("cannot prewrite file: %v", err)
	}

	if err := DownloadFile(srv.URL, path, "f", wantSum); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != body {
		t.Errorf("file content = %q, want %q (wrong-MD5 full file must be re-downloaded)", got, body)
	}
}

// TestDownloadFileOversizedFileRedownloads covers a file larger than the
// server's Content-Length (e.g. a leftover of the old append bug): it is not
// complete, so it must be truncated and re-downloaded, not skipped.
func TestDownloadFileOversizedFileRedownloads(t *testing.T) {
	const body = "HELLO" // 5 bytes

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("HELLOEXTRA"), 0644); err != nil {
		t.Fatalf("cannot prewrite oversized file: %v", err)
	}

	if err := DownloadFile(srv.URL, path, "f", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("GET count = %d, want 1 (oversized file must be re-downloaded)", n)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != body {
		t.Errorf("file content = %q, want %q (oversized file must be truncated and replaced)", got, body)
	}
}

// TestDownloadFileAlreadyCompleteCorrectMD5Skips pins the skip path: a
// complete file whose MD5 matches is accepted without re-downloading.
func TestDownloadFileAlreadyCompleteCorrectMD5Skips(t *testing.T) {
	const body = "HELLO" // 5 bytes
	wantSum := md5Hex(body)

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatalf("cannot prewrite file: %v", err)
	}

	if err := DownloadFile(srv.URL, path, "f", wantSum); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := gets.Load(); n != 0 {
		t.Errorf("GET count = %d, want 0 (correct file must not be re-downloaded)", n)
	}
}
