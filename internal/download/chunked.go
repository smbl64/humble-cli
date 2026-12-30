package download

import (
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/schollz/progressbar/v3"
)

// chunkSpec is one inclusive byte range [start, end] of the target file.
type chunkSpec struct {
	start, end uint64
}

// planChunks splits [0, size) into chunkSize-aligned pieces, dropping the
// pieces already covered by an existing contiguous prefix [0, existing) and
// clamping the piece that straddles the prefix boundary. This is what makes
// chunked mode resume-aware: a partially downloaded file only re-requests
// the missing tail, matching the single-stream resume contract.
func planChunks(size, chunkSize, existing uint64) []chunkSpec {
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
	}
	var out []chunkSpec
	for pos := uint64(0); pos < size; pos += chunkSize {
		end := pos + chunkSize - 1
		if end >= size {
			end = size - 1
		}
		if end < existing {
			continue // fully inside the existing prefix
		}
		start := pos
		if start < existing {
			start = existing // straddles the boundary; only fetch the rest
		}
		out = append(out, chunkSpec{start, end})
	}
	return out
}

// rangeSet tracks completed byte intervals and answers "how many bytes are
// contiguously present from offset 0". On chunked failure the file is
// truncated to that prefix so the single-stream resume path (append mode)
// never sees garbage beyond the verified data.
type rangeSet struct {
	mu   sync.Mutex
	done [][2]uint64 // inclusive intervals, disjoint after insert
}

func (r *rangeSet) add(start, end uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, iv := range r.done {
		if iv[0] <= end && start <= iv[1] { // overlaps: merge
			if start < iv[0] {
				r.done[i][0] = start
			}
			if end > iv[1] {
				r.done[i][1] = end
			}
			return
		}
	}
	r.done = append(r.done, [2]uint64{start, end})
}

// prefix returns the length of the contiguous covered run starting at 0.
func (r *rangeSet) prefix() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	// insertion-sort style merge into a fresh slice (chunk counts are small)
	ivs := make([][2]uint64, len(r.done))
	copy(ivs, r.done)
	for i := 1; i < len(ivs); i++ {
		for j := i; j > 0 && ivs[j][0] < ivs[j-1][0]; j-- {
			ivs[j], ivs[j-1] = ivs[j-1], ivs[j]
		}
	}
	var cur uint64
	for _, iv := range ivs {
		if iv[0] > cur {
			break
		}
		if iv[1]+1 > cur {
			cur = iv[1] + 1
		}
	}
	return cur
}

// probeRangeSupport checks that the server honors arbitrary Range offsets
// (the single-stream resume path only proves "bytes=<size>-" works; chunked
// mode needs arbitrary offsets). A 206 with a parseable Content-Range total
// is required; a 200 answer means Range was ignored.
func probeRangeSupport(url string) (total int64, ok bool, err error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, false, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Range", "bytes=0-0")

	resp, err := httpClient().Do(req)
	if err != nil {
		return 0, false, fmt.Errorf("range probe failed: %w", err)
	}
	defer drainAndClose(resp)

	switch resp.StatusCode {
	case http.StatusPartialContent:
		t, parsed := contentRangeTotal(resp.Header.Get("Content-Range"))
		if !parsed {
			return 0, false, nil
		}
		return t, true, nil
	case http.StatusOK:
		// Range ignored: chunking is off the table for this server.
		return -1, false, nil
	default:
		return 0, false, newHTTPError(resp)
	}
}

// downloadChunked fetches a large file with multiple Range requests writing
// into a preallocated file via WriteAt. Parallelism adapts to the shared
// semaphore: the base token is held exclusively; extra chunk connections
// are only taken when the budget has spare capacity, so total streams never
// exceed the caller's --concurrency and progress is deadlock-free.
func downloadChunked(url, filePath, title string, existing, expectedSize uint64, opts Options) error {
	if opts.Sem != nil {
		opts.Sem.Acquire()
		defer opts.Sem.Release()
	}

	total, ok, err := probeRangeSupport(url)
	if err != nil {
		return err
	}
	if !ok {
		return errRangeUnsupported
	}
	if total <= 0 {
		total = int64(expectedSize)
	}

	file, err := os.OpenFile(filePath, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	existing = uint64(info.Size())
	if existing >= uint64(total) {
		fmt.Println("  Nothing to do. File already exists.")
		return nil
	}

	// Preallocate: keeps every WriteAt in range and lets completed chunks
	// land out of order. Bytes past the verified prefix are zeros until the
	// chunk that owns them arrives.
	if err := file.Truncate(total); err != nil {
		return fmt.Errorf("failed to preallocate file: %w", err)
	}

	plan := planChunks(uint64(total), opts.ChunkSize, existing)
	completed := &rangeSet{}
	if existing > 0 {
		completed.add(0, existing-1)
	}

	var bar *progressbar.ProgressBar
	if !opts.Quiet {
		bar = newProgressBar(title, int64(total))
		bar.Set64(int64(existing))
	}
	var barMu sync.Mutex
	var progress atomic.Uint64
	progress.Store(existing)
	tick := func(n int) {
		progress.Add(uint64(n))
		if bar != nil {
			barMu.Lock()
			bar.Set64(int64(progress.Load()))
			barMu.Unlock()
		}
	}

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	var canceled atomic.Bool
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		canceled.Store(true)
	}

	for _, chunk := range plan {
		if canceled.Load() {
			break
		}
		if opts.Sem != nil && opts.Sem.TryAcquire() {
			wg.Add(1)
			go func(c chunkSpec) {
				defer wg.Done()
				defer opts.Sem.Release()
				if err := fetchChunk(url, file, c, completed, opts, tick); err != nil {
					recordErr(err)
				}
			}(chunk)
			continue
		}
		// No spare token (or no budget at all): run inline on the base
		// token so the file always advances even when the queue is busy.
		if err := fetchChunk(url, file, chunk, completed, opts, tick); err != nil {
			recordErr(err)
			break
		}
	}
	wg.Wait()

	if firstErr != nil {
		// Roll the file back to the verified contiguous prefix so a later
		// resume (chunked or single-stream append) never trusts holes.
		if truncErr := file.Truncate(int64(completed.prefix())); truncErr != nil {
			return fmt.Errorf("%w (and restoring the partial file failed: %v)", firstErr, truncErr)
		}
		return firstErr
	}

	info, err = file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	if info.Size() != total {
		return &incompleteError{got: info.Size(), want: total}
	}
	if bar != nil {
		bar.Finish()
	}
	return nil
}

// fetchChunk downloads one range with per-chunk retry and backoff, so a
// single flaky connection costs only its own chunk.
func fetchChunk(url string, file *os.File, c chunkSpec, completed *rangeSet, opts Options, tick func(int)) error {
	want := int64(c.end-c.start) + 1
	var lastErr error
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		err := fetchChunkOnce(url, file, c, completed, opts, tick, want)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt < opts.MaxAttempts && isRetryable(err) {
			sleepFn(backoffDelay(attempt, retryAfterOf(err)))
			continue
		}
		break
	}
	return fmt.Errorf("chunk %d-%d failed: %w", c.start, c.end, lastErr)
}

func fetchChunkOnce(url string, file *os.File, c chunkSpec, completed *rangeSet, opts Options, tick func(int), want int64) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c.start, c.end))

	resp, err := httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("chunk request failed: %w", err)
	}
	defer drainAndClose(resp)

	if resp.StatusCode == http.StatusOK {
		// Full body instead of the requested slice: unusable, and it means
		// this server ignores arbitrary ranges.
		return errRangeUnsupported
	}
	if resp.StatusCode != http.StatusPartialContent {
		return newHTTPError(resp)
	}

	written, err := streamCopy(&writeAtWriter{file: file, off: int64(c.start), remaining: want}, resp.Body, opts.StallTimeout, tick)
	if err != nil {
		return fmt.Errorf("error reading chunk: %w", err)
	}
	if written != want {
		return &incompleteError{got: written, want: want}
	}
	completed.add(c.start, c.end)
	return nil
}

// writeAtWriter writes sequentially through pwrite at a fixed offset,
// truncating any over-delivered body so chunks cannot overwrite each other.
// Concurrent WriteAt calls on one *os.File are safe (pwrite, no file offset).
type writeAtWriter struct {
	file      *os.File
	off       int64
	remaining int64
}

func (w *writeAtWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		p = p[:w.remaining]
	}
	n, err := w.file.WriteAt(p, w.off)
	w.off += int64(n)
	w.remaining -= int64(n)
	return n, err
}

// newProgressBar builds the standard per-file progress bar.
func newProgressBar(title string, max int64) *progressbar.ProgressBar {
	return progressbar.NewOptions64(
		max,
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
}
