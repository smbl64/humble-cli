package commands

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/smbl64/humble-cli/v2/internal/download"
)

// DownloadOptions carries the CLI download performance flags from
// download/bulk-download down to the download queue.
type DownloadOptions struct {
	// Concurrency is the total budget of in-flight HTTP streams: how many
	// files run in parallel, and (spare budget permitting) how many extra
	// range connections a chunked large file may borrow.
	Concurrency int
	// Chunked enables multi-connection range downloads for large files.
	Chunked bool
}

// defaultConcurrency is the per-bundle parallelism used when the caller
// does not set one (zero value from tests or library use).
const defaultConcurrency = 4

// downloadJob is one file to fetch: everything DownloadBundle computed in
// its filtering loop, detached so the fetches can run out of order.
type downloadJob struct {
	url      string
	path     string
	filename string
	product  string // for error reporting
	fileSize uint64 // API-declared size; 0 means "discover via HEAD"
}

// toDownloadOptions maps CLI flags to download package options.
func (o DownloadOptions) toDownloadOptions() download.Options {
	opts := download.DefaultOptions()
	opts.Chunked = o.Chunked
	return opts
}

// runDownloadJobs downloads the flattened file list through a worker pool
// bounded by Concurrency, reusing one connection pool across all files.
//
// Semantics change from the old abort-on-first-error loop: one dead file no
// longer burns the whole bundle run. Failures are collected and reported
// together at the end (mirroring DownloadBundles' per-bundle collection),
// but each failure keeps its error chain (errors.Join) so callers can still
// classify it with errors.As. A 401/403 answer means the session is dead:
// remaining files are skipped instead of hammered.
// With Concurrency == 1 the sequential UX is preserved: per-file progress
// bars, immediate completion lines.
func runDownloadJobs(jobs []downloadJob, opts DownloadOptions) error {
	if len(jobs) == 0 {
		return nil
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = defaultConcurrency
	}
	// The stream budget is exactly --concurrency regardless of job count:
	// a single large file must be able to spread its range chunks over the
	// whole budget. Only the worker count adapts to the queue length.
	workers := concurrency
	if workers > len(jobs) {
		workers = len(jobs)
	}

	dlOpts := opts.toDownloadOptions()
	dlOpts.Sem = download.NewSemaphore(concurrency)
	// Parallel mode: per-file progress bars interleave into noise, so the
	// queue prints one status line per file as it finishes instead.
	dlOpts.Quiet = concurrency > 1

	queue := make(chan downloadJob)

	var mu sync.Mutex
	var failed []error
	var deadSession atomic.Bool

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range queue {
				if deadSession.Load() {
					continue // session is gone; drain the queue without fetching
				}
				err := download.DownloadFileWithOptions(job.url, job.path, job.filename, job.fileSize, dlOpts)
				if err != nil {
					wrapped := fmt.Errorf("%s (%s): %w", job.product, job.filename, err)
					mu.Lock()
					failed = append(failed, wrapped)
					mu.Unlock()
					if download.IsDeadSession(err) {
						deadSession.Store(true)
					}
					if dlOpts.Quiet {
						fmt.Printf("  Failed '%s': %v\n", job.filename, err)
					}
					continue
				}
				if dlOpts.Quiet {
					fmt.Printf("  Downloaded %s\n", job.filename)
				}
			}
		}()
	}

	for _, job := range jobs {
		queue <- job
	}
	close(queue)
	wg.Wait()

	if len(failed) > 0 {
		return fmt.Errorf("%d file(s) failed to download: %w", len(failed), errors.Join(failed...))
	}
	return nil
}
