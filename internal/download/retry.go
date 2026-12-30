package download

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

const (
	// baseRetryDelay and maxRetryDelay bound the exponential backoff.
	baseRetryDelay = 2 * time.Second
	maxRetryDelay  = 30 * time.Second
)

// sleepFn exists so tests can observe and skip real backoff sleeps.
var sleepFn = time.Sleep

// errRangeUnsupported is the sentinel that a range request was answered
// with a full 200 response: the server (or a proxy) does not honor Range
// headers, so chunked mode must give up and resume as a single stream.
var errRangeUnsupported = errors.New("server does not support range requests")

// httpError represents an HTTP error with status code. Retry-After (when
// the server sent one) is captured so the retry loop can honor it.
type httpError struct {
	statusCode int
	message    string
	retryAfter time.Duration
}

func (e *httpError) Error() string {
	return e.message
}

// newHTTPError builds an httpError from a response, parsing Retry-After.
func newHTTPError(resp *http.Response) *httpError {
	return &httpError{
		statusCode: resp.StatusCode,
		message:    fmt.Sprintf("HTTP %d: %s", resp.StatusCode, resp.Status),
		retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
	}
}

// stalledError is returned when the no-progress watchdog closed the body.
type stalledError struct {
	timeout time.Duration
}

func (e *stalledError) Error() string {
	return fmt.Sprintf("stalled: no data received for %v", e.timeout)
}

// incompleteError is returned when a stream ends at EOF but fewer bytes
// were received than the server declared. The old code treated any EOF as
// success, so a silently truncated transfer was reported as complete.
type incompleteError struct {
	got, want int64
}

func (e *incompleteError) Error() string {
	return fmt.Sprintf("connection ended early: got %d of %d bytes", e.got, e.want)
}

// parseRetryAfter interprets a Retry-After header value (delta-seconds or
// HTTP-date). Zero/negative/unparsable values return 0.
func parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		if d := time.Until(date); d > 0 {
			return d
		}
	}
	return 0
}

// retryableStatus reports whether an HTTP status is worth retrying:
// rate limiting and transient server-side failures. Everything else (403,
// 404, ...) is a permanent answer for this URL and stays fatal, keeping the
// issue #232 contract that dead-session 403s never retry.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, // 408
		http.StatusTooEarly,        // 425
		http.StatusTooManyRequests, // 429
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

// isRetryable checks if an error should trigger a retry.
//
// Policy: network/timeout errors retry (as before); HTTP 429/408/5xx retry
// with backoff (new — the CDN rate-limits and flakes, and failing the whole
// file for one 503 wasted the entire attempt); HTTP 416 retries because the
// invalid partial was already deleted and a fresh start can succeed; every
// other HTTP status and range-unsupported stay non-retryable.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, errRangeUnsupported) {
		return false
	}

	// Check for timeout errors (bare and wrapped).
	if os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	// Don't retry permanent HTTP errors, also through %w wrapping.
	var httpErr *httpError
	if errors.As(err, &httpErr) {
		if httpErr.statusCode == http.StatusRequestedRangeNotSatisfiable {
			// The partial file was deleted; retry from scratch instead of
			// forcing the user to re-run the whole command.
			return true
		}
		return retryableStatus(httpErr.statusCode)
	}

	// Stalled streams, truncated transfers and network errors are retryable:
	// anything that is NOT a permanent HTTP answer can make progress on a
	// resume.
	return true
}

// IsDeadSession reports whether err is an HTTP 401/403 answer: the session
// cookie is rejected and every further signed URL is pointless. The
// download queue uses it to skip the remaining files of a bundle instead
// of hammering a dead session (issue #232's spirit, download-path side).
func IsDeadSession(err error) bool {
	var he *httpError
	if !errors.As(err, &he) {
		return false
	}
	return he.statusCode == http.StatusUnauthorized || he.statusCode == http.StatusForbidden
}

// HTTPStatus reports the HTTP status code embedded in an error chain
// (through wrapping and errors.Join), if any. Lets callers classify a
// download failure without reaching into the unexported error type.
func HTTPStatus(err error) (int, bool) {
	var he *httpError
	if errors.As(err, &he) {
		return he.statusCode, true
	}
	return 0, false
}

// retryAfterOf extracts the server-requested wait from an error chain, if any.
func retryAfterOf(err error) time.Duration {
	var httpErr *httpError
	if errors.As(err, &httpErr) {
		return httpErr.retryAfter
	}
	return 0
}

// backoffDelay computes the wait before retry `attempt` (1-based). A server
// Retry-After wins when it fits the cap; otherwise delay doubles per attempt
// with +/-20% jitter so parallel workers do not retry in lockstep.
func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if retryAfter > 0 {
		if retryAfter > maxRetryDelay {
			return maxRetryDelay
		}
		return retryAfter
	}
	d := baseRetryDelay << (attempt - 1)
	if d > maxRetryDelay || d <= 0 { // overflow guard
		d = maxRetryDelay
	}
	jitter := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(d) * jitter)
}
