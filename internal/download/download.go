package download

import (
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/schollz/progressbar/v3"
)

// DownloadFile downloads a file from url to filePath with retry logic and
// progress bar. It keeps the historical signature: existing callers and
// tests are unaffected. DefaultOptions() (chunked large files, watchdog,
// backoff) apply.
func DownloadFile(url, filePath, title string, expectedSize uint64) error {
	return DownloadFileWithOptions(url, filePath, title, expectedSize, DefaultOptions())
}

// DownloadFileWithOptions runs the attempt/retry loop with tuned Options.
//
// Retry policy: up to MaxAttempts attempts; retryable failures wait with
// exponential backoff (honoring server Retry-After) instead of the old
// fixed 5 s. Retryable = network/timeout, stalled streams, truncated
// streams, HTTP 408/425/429/5xx and 416 (the invalid partial is deleted and
// the run restarts it in place instead of waiting for the next CLI run).
// Permanent HTTP statuses stay fatal, preserving the issue #232 contract.
func DownloadFileWithOptions(url, filePath, title string, expectedSize uint64, opts Options) error {
	opts = opts.normalized()

	var lastErr error
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		err := downloadFileAttempt(url, filePath, title, expectedSize, opts)
		if err == nil {
			return nil
		}
		lastErr = err

		if attempt < opts.MaxAttempts && isRetryable(err) {
			delay := backoffDelay(attempt, retryAfterOf(err))
			if !opts.Quiet {
				fmt.Printf("  Will retry in %d seconds...\n", int(delay.Seconds()))
			}
			sleepFn(delay)
			continue
		}
		break
	}

	if isRetryable(lastErr) {
		return fmt.Errorf("download failed after %d attempts: %w", opts.MaxAttempts, lastErr)
	}
	return lastErr
}

// downloadFileAttempt performs a single download attempt: resolve size,
// pick chunked or single-stream mode, and verify the final byte count.
func downloadFileAttempt(url, filePath, title string, expectedSize uint64, opts Options) error {
	// The CLI always passes the API-declared size; the HEAD (GET fallback)
	// metadata round-trip is therefore only needed when it is missing.
	if expectedSize == 0 {
		size, err := GetContentLength(url)
		if err != nil {
			return fmt.Errorf("failed to get content length: %w", err)
		}
		expectedSize = size
	}

	existing, err := existingFileSize(filePath)
	if err != nil {
		return err
	}
	if existing >= expectedSize {
		if !opts.Quiet {
			fmt.Println("  Nothing to do. File already exists.")
		}
		return nil
	}

	if opts.Chunked && expectedSize >= opts.ChunkThreshold {
		err := downloadChunked(url, filePath, title, existing, expectedSize, opts)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errRangeUnsupported) {
			return err
		}
		// Server ignores arbitrary ranges (or a chunk got a full 200). The
		// chunked path already rolled the file back to its verified prefix,
		// so fall through to the single-stream resume path for this attempt.
	}

	return downloadSequential(url, filePath, title, expectedSize, opts)
}

// existingFileSize reports the current size of filePath (0 when missing).
func existingFileSize(filePath string) (uint64, error) {
	info, err := os.Stat(filePath)
	if err == nil {
		return uint64(info.Size()), nil
	}
	if !os.IsNotExist(err) {
		return 0, fmt.Errorf("failed to stat file: %w", err)
	}
	return 0, nil
}

// downloadSequential is the classic single-stream path: resume via
// Range: bytes=<size>-, watchdog-guarded copy, and a final size check.
func downloadSequential(url, filePath, title string, expectedSize uint64, opts Options) error {
	if opts.Sem != nil {
		opts.Sem.Acquire()
		defer opts.Sem.Release()
	}

	file, downloaded, err := openFileForWrite(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	if downloaded >= expectedSize {
		if !opts.Quiet {
			fmt.Println("  Nothing to do. File already exists.")
		}
		return nil
	}

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	if downloaded > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", downloaded))
	}

	resp, err := httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("download request failed: %w", err)
	}
	defer drainAndClose(resp)

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// HTTP 416: Range not satisfiable - file changed or partial file is
		// corrupt. Delete the partial file; 416 is retryable, so the next
		// attempt restarts from scratch within the same run.
		file.Close()
		if rmErr := os.Remove(filePath); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("failed to delete invalid partial file: %w", rmErr)
		}
		return &httpError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("HTTP 416: partial download invalid, deleted %s to restart", filePath),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return newHTTPError(resp)
	}

	// Expected final size per the server's own headers (the API-declared
	// size can be stale; the response is authoritative when it speaks).
	total := responseTotal(resp, downloaded)

	if downloaded > 0 && resp.StatusCode == http.StatusOK {
		// We asked to resume but the server sent the whole file: appending
		// it would corrupt the file with a duplicated prefix (the old code
		// did exactly that and never noticed). Restart from byte zero.
		if !opts.Quiet {
			fmt.Println("  Server ignored the resume request, restarting the download")
		}
		if err := file.Truncate(0); err != nil {
			return fmt.Errorf("failed to reset partial file: %w", err)
		}
		downloaded = 0
	}

	var bar *progressbar.ProgressBar
	if !opts.Quiet {
		max := int64(expectedSize)
		if total > 0 {
			max = total
		}
		bar = newProgressBar(title, max)
		bar.Set64(int64(downloaded))
	}

	_, err = streamCopy(file, resp.Body, opts.StallTimeout, func(n int) {
		downloaded += uint64(n)
		if bar != nil {
			bar.Set64(int64(downloaded))
		}
	})
	if err != nil {
		return fmt.Errorf("error reading response: %w", err)
	}

	// Trust-but-verify: EOF with fewer bytes than declared is a truncated
	// transfer, not a completed one. The partial file stays on disk and the
	// retry loop resumes it (the old code reported success on truncation).
	if total >= 0 && int64(downloaded) != total {
		return &incompleteError{got: int64(downloaded), want: total}
	}

	if bar != nil {
		bar.Finish()
	}
	if !opts.Quiet {
		fmt.Printf("  Downloaded %s\n", title)
	}
	return nil
}

// openFileForWrite opens a file for writing, creating it if necessary.
// Append mode keeps resume semantics: writes land after existing bytes.
// Returns the file, current size, and any error.
func openFileForWrite(filePath string) (*os.File, uint64, error) {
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

// GetContentLength fetches the content length from a URL without downloading,
// using the shared keep-alive client. The whole exchange (headers and the
// bounded body drain of the GET fallback) is bounded by metadataTimeout.
func GetContentLength(url string) (uint64, error) {
	req, cancel := newMetadataRequest(http.MethodHead, url)
	if req == nil {
		return 0, fmt.Errorf("failed to create request")
	}
	defer cancel()

	resp, err := httpClient().Do(req)
	// Some servers don't support HEAD: they either return a network error or
	// a non-200 status (e.g. 405 Method Not Allowed) as a normal response. In
	// either case fall back to a GET without reading the body.
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			drainAndClose(resp)
		}

		req, cancel := newMetadataRequest(http.MethodGet, url)
		if req == nil {
			return 0, fmt.Errorf("failed to create request")
		}
		defer cancel()

		resp, err = httpClient().Do(req)
		if err != nil {
			return 0, fmt.Errorf("failed to get content length: %w", err)
		}
		defer drainAndClose(resp)
	} else {
		defer drainAndClose(resp)
	}

	// Check HTTP status code
	if resp.StatusCode != http.StatusOK {
		return 0, newHTTPError(resp)
	}

	if resp.ContentLength < 0 {
		return 0, fmt.Errorf("failed to get content length from '%s'", url)
	}

	return uint64(resp.ContentLength), nil
}
