package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smbl64/humble-cli/v2/internal/api"
)

func TestIsAuthError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"auth error", api.NewAuthError(nil), true},
		{"wrapped auth error", fmt.Errorf("bulk: %w", api.NewAuthError(nil)), true},
		{"bundle not found", api.NewBundleNotFoundError(), false},
	}
	for _, tc := range cases {
		if got := isAuthError(tc.err); got != tc.want {
			t.Errorf("%s: isAuthError() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHandleHTTPErrorsAuthError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"401 page case", api.NewAuthError(errors.New("HTTP 401: 401 Unauthorized"))},
		{"signed url case", &api.ApiError{Type: api.AuthError, Message: "could not get signed download URL; is the session key still valid?"}},
	}
	for _, tc := range cases {
		got := HandleHTTPErrors(tc.err)
		if got == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
		if !strings.Contains(got.Error(), "session key") {
			t.Errorf("%s: message = %q, want it to contain %q", tc.name, got.Error(), "session key")
		}
		// The mapped error must stay auth-classified so bulk-download aborts
		// on it; a wrap of apiErr.Err instead of apiErr drops it from the chain.
		if !isAuthError(got) {
			t.Errorf("%s: isAuthError(mapped) = false, want the AuthError kept in the chain", tc.name)
		}
	}
}

// writeBundleList creates a bulk-download input file with the given content.
func writeBundleList(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bundles.csv")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write bundle list: %v", err)
	}
	return path
}

func TestDownloadBundlesAbortsOnAuthError(t *testing.T) {
	var called []string
	downloadBundleFn = func(bundleKey string, _ []string, _ uint64, _ string, _, _, _ bool) error {
		called = append(called, bundleKey)
		return api.NewAuthError(nil)
	}
	t.Cleanup(func() { downloadBundleFn = DownloadBundle })

	err := DownloadBundles(writeBundleList(t, "b1\nb2\nb3\n"), nil, 0, false, false, false)
	if len(called) != 1 {
		t.Errorf("calls = %v, want exactly 1 (abort on auth error)", called)
	}
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestDownloadBundlesContinuesOnOtherErrors(t *testing.T) {
	var called []string
	downloadBundleFn = func(bundleKey string, _ []string, _ uint64, _ string, _, _, _ bool) error {
		called = append(called, bundleKey)
		return errors.New("boom")
	}
	t.Cleanup(func() { downloadBundleFn = DownloadBundle })

	err := DownloadBundles(writeBundleList(t, "b1\nb2\nb3\n"), nil, 0, false, false, false)
	if len(called) != 3 {
		t.Errorf("calls = %v, want 3 (non-auth failures stay tolerated)", called)
	}
	if err == nil {
		t.Fatal("expected non-nil error so the CLI exits non-zero")
	}
}

// TestDownloadBundlesContinuesOnRateLimitError pins issue #235: a bundle that
// failed because Humble rate limited the signed-URL requests must be reported
// and skipped, not abort the whole bulk run like a dead session does.
func TestDownloadBundlesContinuesOnRateLimitError(t *testing.T) {
	var called []string
	downloadBundleFn = func(bundleKey string, _ []string, _ uint64, _ string, _, _, _ bool) error {
		called = append(called, bundleKey)
		return api.NewNetworkError(errors.New("Humble refused to sign download URLs: HTTP 429: 429 Too Many Requests (rate limiting)"))
	}
	t.Cleanup(func() { downloadBundleFn = DownloadBundle })

	err := DownloadBundles(writeBundleList(t, "b1\nb2\nb3\n"), nil, 0, false, false, false)
	if len(called) != 3 {
		t.Errorf("calls = %v, want 3 (a rate-limited bundle must not abort the bulk run)", called)
	}
	if err == nil {
		t.Fatal("expected non-nil error so the CLI exits non-zero")
	}
}

// TestHandleHTTPErrorsUsesStatus pins that classification trusts
// ApiError.Status over message text: a NetworkError whose message merely
// mentions "404" must not be reclassified as a missing bundle when the real
// HTTP status was something else. Status 0 (no HTTP answer) keeps the legacy
// string fallback.
func TestHandleHTTPErrorsUsesStatus(t *testing.T) {
	cases := []struct {
		name     string
		err      *api.ApiError
		contains string
		notWant  string
	}{
		{
			name:     "status 404 wins",
			err:      &api.ApiError{Type: api.NetworkError, Status: 404, Message: "network error", Err: errors.New("gone")},
			contains: "Bundle not found (404)",
		},
		{
			name:     "status 401 wins",
			err:      &api.ApiError{Type: api.NetworkError, Status: 401, Message: "network error", Err: errors.New("nope")},
			contains: "Unauthorized request (401)",
		},
		{
			name:    "status 503 beats 404 in the message",
			err:     &api.ApiError{Type: api.NetworkError, Status: 503, Message: "network error", Err: errors.New("HTTP 404")},
			notWant: "Bundle not found",
		},
		{
			name:     "status 0 falls back to message matching",
			err:      api.NewNetworkError(errors.New("HTTP 404: 404 Not Found")),
			contains: "Bundle not found (404)",
		},
	}
	for _, tc := range cases {
		got := HandleHTTPErrors(tc.err)
		if got == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
		if tc.contains != "" && !strings.Contains(got.Error(), tc.contains) {
			t.Errorf("%s: message = %q, want it to contain %q", tc.name, got.Error(), tc.contains)
		}
		if tc.notWant != "" && strings.Contains(got.Error(), tc.notWant) {
			t.Errorf("%s: message = %q, must NOT contain %q (status wins over message)", tc.name, got.Error(), tc.notWant)
		}
	}
}

// TestHandleHTTPErrorsRateLimitedPassesThrough pins that the rate-limited
// signing failure keeps its own message: the 429 wording must not be
// remapped into the "session key" or "bundle key" advice.
func TestHandleHTTPErrorsRateLimitedPassesThrough(t *testing.T) {
	err := api.NewNetworkError(errors.New("could not get signed download URLs: HTTP 429: 429 Too Many Requests (Humble may be rate limiting; try again later)"))
	got := HandleHTTPErrors(err)
	if got == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(got.Error(), "rate limiting") {
		t.Errorf("message = %q, want the rate-limiting explanation kept", got.Error())
	}
	if strings.Contains(got.Error(), "session key") || strings.Contains(got.Error(), "bundle key") {
		t.Errorf("message = %q, want no session-key or bundle-key advice for a rate limit", got.Error())
	}
}

func TestDownloadBundlesSuccess(t *testing.T) {
	downloadBundleFn = func(string, []string, uint64, string, bool, bool, bool) error { return nil }
	t.Cleanup(func() { downloadBundleFn = DownloadBundle })

	if err := DownloadBundles(writeBundleList(t, "b1\nb2\n"), nil, 0, false, false, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDownloadBundlesPassesFailOnMissing(t *testing.T) {
	var gotFailOnMissing bool
	downloadBundleFn = func(_ string, _ []string, _ uint64, _ string, _, _, failOnMissing bool) error {
		gotFailOnMissing = failOnMissing
		return nil
	}
	t.Cleanup(func() { downloadBundleFn = DownloadBundle })

	err := DownloadBundles(writeBundleList(t, "b1\n"), nil, 0, false, false, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !gotFailOnMissing {
		t.Error("failOnMissing = false, want true passed through to per-bundle download")
	}
}

func TestFailedDownloadsError(t *testing.T) {
	cases := []struct {
		name    string
		failed  []string
		wantNil bool
		wantMsg string
	}{
		{name: "no failures", failed: nil, wantNil: true},
		{
			name:    "one failure",
			failed:  []string{"Game A: a.zip: HTTP 404: 404 Not Found"},
			wantMsg: "1 file(s) failed to download",
		},
	}
	for _, tc := range cases {
		err := failedDownloadsError(tc.failed)
		if tc.wantNil {
			if err != nil {
				t.Errorf("%s: failedDownloadsError() = %v, want nil", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: failedDownloadsError() = nil, want error containing %q", tc.name, tc.wantMsg)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantMsg) {
			t.Errorf("%s: error = %q, want it to contain %q", tc.name, err.Error(), tc.wantMsg)
		}
		if !strings.Contains(err.Error(), tc.failed[0]) {
			t.Errorf("%s: error = %q, want it to contain the failed entry %q", tc.name, err.Error(), tc.failed[0])
		}
	}
}

func TestMissingLinksError(t *testing.T) {
	unavailable := []string{"Game: foo.zip"}
	cases := []struct {
		name          string
		unavailable   []string
		failOnMissing bool
		wantErr       bool
	}{
		{"no skips", nil, false, false},
		{"skips are allowed by default", unavailable, false, false},
		{"skips are an error with fail-on-missing", unavailable, true, true},
	}
	for _, tc := range cases {
		err := missingLinksError(tc.unavailable, tc.failOnMissing)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: missingLinksError() error = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
	}
}
