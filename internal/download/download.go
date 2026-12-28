package download

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/schollz/progressbar/v3"
)

const (
	retryCount            = 3
	responseHeaderTimeout = 30 * time.Second
)

// retryDelay is the pause between download attempts. A variable, not a
// constant, so tests can shorten it without waiting on the production delay.
var retryDelay = 5 * time.Second

// errRangeRestart signals that the server refused our resume range (HTTP 416)
// and the stale partial file was discarded, so the download should start over
// from byte 0. A restart is not a retry: it costs an attempt but no delay.
var errRangeRestart = errors.New("range not satisfiable, restarting")

// DownloadFile downloads a file from url to filePath with retry logic and progress bar
func DownloadFile(url, filePath, title string, expectedSize uint64) error {
	retries := retryCount

	for retries > 0 {
		err := downloadFileAttempt(url, filePath, title)
		if err == nil {
			return nil
		}

		retries--

		// The partial file is gone and the next attempt starts from byte 0,
		// so there is nothing to wait for.
		if errors.Is(err, errRangeRestart) {
			continue
		}

		if retries > 0 && isRetryable(err) {
			fmt.Printf("  Will retry in %d seconds...\n", int(retryDelay.Seconds()))
			time.Sleep(retryDelay)
			continue
		}

		return err
	}

	return fmt.Errorf("download failed after %d attempts", retryCount)
}

// httpError represents an HTTP error with status code
type httpError struct {
	statusCode int
	message    string
}

func (e *httpError) Error() string {
	return e.message
}

// retryable reports whether the status is worth another attempt: only the
// transient server-side ones are. Every other 4xx (dead session, wrong bundle
// key, unsatisfiable range) fails the same way twice.
func (e *httpError) retryable() bool {
	switch e.statusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return e.statusCode >= 500
}

// isRetryable checks if an error should trigger a retry. Transient conditions
// qualify: network failures (connection refused, DNS, reset peers), timeouts,
// and transient HTTP statuses (408, 429, 5xx). Everything else - including
// other HTTP statuses and local filesystem problems - does not.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}

	// HTTP status errors, also through %w wrapping
	var httpErr *httpError
	if errors.As(err, &httpErr) {
		return httpErr.retryable()
	}

	// Local filesystem problems (bad path, permissions, disk full) do not
	// heal by asking again, and os.IsTimeout on such an error describes the
	// disk, not the network.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}

	// Timeouts (os.IsTimeout) and network errors land here and are retryable.
	return true
}

// downloadFileAttempt performs a single download attempt
func downloadFileAttempt(url, filePath, title string) error {
	// Check if file exists and get current size
	file, downloaded, err := openFileForWrite(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	// Get the current content length from the server
	expectedSize, err := GetContentLength(url)
	if err != nil {
		return fmt.Errorf("failed to get content length: %w", err)
	}

	// If file is already complete, skip
	if downloaded >= expectedSize {
		fmt.Println("  Nothing to do. File already exists.")
		return nil
	}

	// Create HTTP client. Use Transport.ResponseHeaderTimeout so the
	// timeout only covers waiting for response headers, not the
	// (potentially very long) body transfer of large files.
	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: responseHeaderTimeout,
		},
	}

	// Create request with Range header for resume capability
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	if downloaded > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", downloaded))
	}

	// Perform request
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download request failed: %w", err)
	}
	defer resp.Body.Close()

	// Check status code
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// HTTP 416: the server will not serve the range we asked for, so the
		// partial file is stale or corrupt. Drop it and let the caller restart
		// from scratch; with nothing on disk there is nothing to restart, so
		// report the plain status instead.
		if downloaded > 0 {
			file.Close()
			if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("failed to remove partial %s: %w", filePath, err)
			}
			return errRangeRestart
		}
		return &httpError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("HTTP 416: %s", resp.Status),
		}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &httpError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("HTTP %d: %s", resp.StatusCode, resp.Status),
		}
	}

	// Create progress bar
	bar := progressbar.NewOptions64(
		int64(expectedSize),
		progressbar.OptionSetDescription(fmt.Sprintf("  Downloading %s", title)),
		progressbar.OptionSetWriter(os.Stdout),
		progressbar.OptionShowBytes(true),
		progressbar.OptionSetWidth(40),
		progressbar.OptionThrottle(65*time.Millisecond),
		progressbar.OptionShowCount(),
		progressbar.OptionOnCompletion(func() {
			fmt.Println()
		}),
		progressbar.OptionSpinnerType(14),
		progressbar.OptionFullWidth(),
		progressbar.OptionSetRenderBlankState(true),
	)

	// Set initial progress if resuming
	if downloaded > 0 {
		bar.Set64(int64(downloaded))
	}

	// Download in chunks
	buf := make([]byte, 32*1024) // 32KB buffer
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, writeErr := file.Write(buf[:n])
			if writeErr != nil {
				return fmt.Errorf("failed to write to file: %w", writeErr)
			}

			downloaded += uint64(n)
			bar.Set64(int64(downloaded))
		}

		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("error reading response: %w", err)
		}
	}

	bar.Finish()
	fmt.Printf("  Downloaded %s\n", title)
	return nil
}

// openFileForWrite opens a file for writing, creating it if necessary
// Returns the file, current size, and any error
func openFileForWrite(filePath string) (*os.File, uint64, error) {
	// Check if file exists
	info, err := os.Stat(filePath)
	if err == nil {
		// File exists, open for append
		file, err := os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, 0, err
		}
		return file, uint64(info.Size()), nil
	}

	if !os.IsNotExist(err) {
		return nil, 0, err
	}

	// File doesn't exist, create it
	file, err := os.Create(filePath)
	if err != nil {
		return nil, 0, err
	}

	return file, 0, nil
}

// GetContentLength fetches the content length from a URL without downloading
func GetContentLength(url string) (uint64, error) {
	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	resp, err := client.Head(url)
	// Some servers don't support HEAD: they either return a network error or
	// a non-200 status (e.g. 405 Method Not Allowed) as a normal response. In
	// either case fall back to a GET without reading the body.
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}

		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return 0, fmt.Errorf("failed to create request: %w", err)
		}

		resp, err = client.Do(req)
		if err != nil {
			return 0, fmt.Errorf("failed to get content length: %w", err)
		}
		defer resp.Body.Close()
	} else {
		defer resp.Body.Close()
	}

	// Check HTTP status code
	if resp.StatusCode != http.StatusOK {
		return 0, &httpError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("HTTP %d: %s", resp.StatusCode, resp.Status),
		}
	}

	if resp.ContentLength < 0 {
		return 0, fmt.Errorf("failed to get content length from '%s'", url)
	}

	return uint64(resp.ContentLength), nil
}
