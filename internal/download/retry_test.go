package download

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestBackoffDelayExponentialCapped(t *testing.T) {
	// attempt 1: base 2s with +/-20% jitter
	for i := 0; i < 50; i++ {
		d := backoffDelay(1, 0)
		if d < 1600*time.Millisecond || d > 2400*time.Millisecond {
			t.Fatalf("attempt 1 delay = %v, want within 2s +/-20%%", d)
		}
	}
	// attempt 2: doubled
	for i := 0; i < 50; i++ {
		d := backoffDelay(2, 0)
		if d < 3200*time.Millisecond || d > 4800*time.Millisecond {
			t.Fatalf("attempt 2 delay = %v, want within 4s +/-20%%", d)
		}
	}
	// far attempts hit the cap, never exceed it
	for i := 0; i < 50; i++ {
		d := backoffDelay(10, 0)
		if d > 36*time.Second || d < 24*time.Second {
			t.Fatalf("attempt 10 delay = %v, want capped near 30s", d)
		}
	}
}

func TestBackoffDelayHonorsRetryAfter(t *testing.T) {
	if d := backoffDelay(1, 5*time.Second); d != 5*time.Second {
		t.Errorf("retryAfter 5s: got %v, want exactly 5s", d)
	}
	if d := backoffDelay(2, 10*time.Minute); d != maxRetryDelay {
		t.Errorf("retryAfter 10min: got %v, want capped at %v", d, maxRetryDelay)
	}
}

func TestBackoffDelayJitterNotConstant(t *testing.T) {
	seen := make(map[time.Duration]bool)
	for i := 0; i < 10; i++ {
		seen[backoffDelay(3, 0)] = true
	}
	if len(seen) < 2 {
		t.Fatal("backoff jitter produced identical delays; parallel workers would retry in lockstep")
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"120", 120 * time.Second},
		{"0", 0},
		{"-5", 0},
		{"", 0},
		{"garbage", 0},
		{time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat), 0}, // >0, checked loosely below
	}
	for _, tc := range cases {
		got := parseRetryAfter(tc.value)
		if tc.value == "" || tc.value == "0" || tc.value == "-5" || tc.value == "garbage" {
			if got != 0 {
				t.Errorf("parseRetryAfter(%q) = %v, want 0", tc.value, got)
			}
			continue
		}
		if tc.value == "120" {
			if got != 120*time.Second {
				t.Errorf("parseRetryAfter(120) = %v, want 120s", got)
			}
			continue
		}
		// HTTP-date in the near future: must be a small positive duration.
		if got <= 0 || got > time.Minute {
			t.Errorf("parseRetryAfter(http-date +10s) = %v, want (0, 1m]", got)
		}
	}
}

func TestRetryableStatusClasses(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusRequestTimeout, true},
		{http.StatusForbidden, false}, // issue #232 contract stays
		{http.StatusNotFound, false},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		err := fmt.Errorf("wrapped: %w", &httpError{statusCode: tc.status, message: "boom"})
		if got := isRetryable(err); got != tc.want {
			t.Errorf("status %d: isRetryable = %v, want %v", tc.status, got, tc.want)
		}
	}
}

func Test416IsRetryableInRun(t *testing.T) {
	// 416 deletes the invalid partial; the run should restart the file
	// instead of failing until the next CLI invocation.
	err := &httpError{statusCode: http.StatusRequestedRangeNotSatisfiable, message: "HTTP 416"}
	if !isRetryable(err) {
		t.Fatal("isRetryable(416) = false, want true (restart in the same run)")
	}
}

func TestRangeUnsupportedNotRetryable(t *testing.T) {
	wrapped := fmt.Errorf("chunk 0-99 failed: %w", errRangeUnsupported)
	if isRetryable(wrapped) {
		t.Fatal("isRetryable(errRangeUnsupported) = true, want false (fall back instead)")
	}
}

func TestStalledAndIncompleteRetryable(t *testing.T) {
	if !isRetryable(&stalledError{timeout: time.Minute}) {
		t.Error("stalled stream must be retryable")
	}
	if !isRetryable(&incompleteError{got: 10, want: 50}) {
		t.Error("truncated transfer must be retryable (resume fills the rest)")
	}
	if isRetryable(nil) {
		t.Error("nil must not be retryable")
	}
	if !isRetryable(errors.New("dial tcp: lookup failed")) {
		t.Error("network error must stay retryable")
	}
}
