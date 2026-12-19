package download

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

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

// TestIsRetryableWrappedHTTPError pins the classifier bug behind issue #232:
// an HTTP status error wrapped with %w (as downloadFileAttempt does) must not
// be retried. Previously the bare type assertion missed the wrapper and every
// 403 from a dead session retried 3x with 5s delays.
func TestIsRetryableWrappedHTTPError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped http error", fmt.Errorf("failed to get content length: %w", &httpError{statusCode: 403, message: "HTTP 403"}), false},
		{"bare http error", &httpError{statusCode: 404, message: "HTTP 404"}, false},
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
