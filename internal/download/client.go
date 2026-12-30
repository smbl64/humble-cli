package download

import (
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

// drainAndClose discards a bounded amount of the response body before
// closing it. Closing an undrained body (with data still buffered) prevents
// the underlying connection from being reused, defeating the shared pool.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
	resp.Body.Close()
}
