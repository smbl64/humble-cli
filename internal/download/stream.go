package download

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// CopyBufferSize is the transfer buffer. The old 32 KB manual read loop made
// the copy syscall-bound on fast links; 256 KB amortizes read+write far
// better while staying cache-friendly.
const CopyBufferSize = 256 * 1024

// streamCopy copies src to dst with:
//   - a large copy buffer (vs. the old 32 KB manual loop),
//   - a no-progress watchdog: if the body delivers zero bytes for
//     stallTimeout the body is force-closed and a *stalledError returned.
//     ResponseHeaderTimeout only covers headers; without this a stalled
//     connection hangs forever and freezes every queued file behind it.
//   - per-chunk progress reporting through onProgress.
//
// Returns bytes copied and either nil (clean EOF) or the read error.
func streamCopy(dst io.Writer, src io.ReadCloser, stallTimeout time.Duration, onProgress func(n int)) (int64, error) {
	buf := make([]byte, CopyBufferSize)
	var total int64
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())

	var stalled atomic.Bool
	done := make(chan struct{})
	defer close(done)

	if stallTimeout > 0 {
		go func() {
			interval := stallTimeout / 4
			if interval < 50*time.Millisecond {
				interval = 50 * time.Millisecond
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					last := time.Unix(0, lastProgress.Load())
					if time.Since(last) > stallTimeout {
						stalled.Store(true)
						// Closing mid-Read makes the read loop fail fast.
						_ = src.Close()
						return
					}
				}
			}
		}()
	}

	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total, fmt.Errorf("failed to write to file: %w", werr)
			}
			total += int64(n)
			lastProgress.Store(time.Now().UnixNano())
			if onProgress != nil {
				onProgress(n)
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			if stalled.Load() {
				return total, &stalledError{timeout: stallTimeout}
			}
			return total, rerr
		}
	}
}

// responseTotal computes the expected final file size implied by a response:
// for 206 the full size comes from Content-Range; for 200 it is the bytes
// already on disk plus ContentLength. Returns -1 when unknowable (e.g.
// chunked encoding without Content-Length), in which case EOF is trusted
// exactly like the old code did.
func responseTotal(resp *http.Response, alreadyOnDisk uint64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok {
			return total
		}
		return -1
	}
	if resp.ContentLength >= 0 {
		return int64(alreadyOnDisk) + resp.ContentLength
	}
	return -1
}

// contentRangeTotal parses the total-size field of a Content-Range header
// ("bytes 0-999/1000" or "bytes */1000").
func contentRangeTotal(value string) (int64, bool) {
	slash := strings.LastIndex(value, "/")
	if slash < 0 {
		return 0, false
	}
	total, err := strconv.ParseInt(strings.TrimSpace(value[slash+1:]), 10, 64)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}
