package download

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Shared HTTP client used for every file, attempt and metadata request.
//
// Creating a fresh client/transport per attempt (the old behaviour) paid a
// full TCP+TLS handshake for every file and every retry and disabled HTTP/2
// (custom transports do not get h2 unless asked). One transport with a warm
// idle pool lets files, resume attempts and range chunks reuse connections.
//
// ResponseHeaderTimeout covers only the wait for response headers, not the
// (potentially very long) body transfer of large files; body stalls are
// handled separately by the read watchdog in streamCopy.
var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          64,
	MaxIdleConnsPerHost:   16, // >= max download concurrency so workers reuse conns
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
}

var sharedClient = &http.Client{Transport: sharedTransport}

// httpClient returns the process-wide download client.
func httpClient() *http.Client {
	return sharedClient
}

// maxErrorDrain bounds how much of an unwanted response body we discard
// while trying to return the connection to the idle pool.
const maxErrorDrain = 1 << 20 // 1 MiB

// metadataTimeout bounds whole metadata/range-probe exchanges (dial,
// headers and body) with a context deadline. ResponseHeaderTimeout alone
// does not cover body reads, and the old GetContentLength had a 10 s client
// Timeout this replaces. drainTimeout bounds how long a drained error body
// may take before the body is force-closed. Both are vars so tests can
// shorten them.
var (
	metadataTimeout = 10 * time.Second
	drainTimeout    = 10 * time.Second
)

// newMetadataRequest builds a HEAD/GET metadata or probe request that is
// cancelled (body included) once metadataTimeout elapses. The returned
// cancel func must be called to release the request context.
func newMetadataRequest(method, url string) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		cancel()
		return nil, func() {}
	}
	return req, cancel
}

// drainAndClose discards a bounded amount of the response body before
// closing it. Closing an undrained body (with data still buffered) prevents
// the underlying connection from being reused, defeating the shared pool.
// A watchdog force-closes the body if the server stops sending, so a stalled
// drain can never block the caller forever.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	watchdog := time.AfterFunc(drainTimeout, func() { resp.Body.Close() })
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
	watchdog.Stop()
	resp.Body.Close()
}
