# Suggested AGENTS.md updates (not applied: protected file)

The perf/download-speed branch changes facts documented in AGENTS.md.
A maintainer should apply equivalent edits to:

1. "### Concurrency" section:
   - Replace "Download retry: 3 attempts with 5-second delay" with:
     - Download queue (`runDownloadJobs` in `internal/commands/download_jobs.go`): worker pool sized by `--concurrency` (default 4); a `download.Semaphore` caps total in-flight HTTP streams across files and range chunks.
     - Download retry: up to 3 attempts with exponential backoff (2s base, 30s cap, jitter), honoring `Retry-After`; retryable = network/timeout, stalled streams, truncated transfers, HTTP 408/425/429/5xx, 416 (partial deleted, restarted in-run); other HTTP statuses stay fatal (issue #232 contract).

2. "### Download Behavior" gotchas section:
   - Progress bars only in sequential mode (`--concurrency 1`); parallel mode prints one status line per file.
   - Files >= 100 MB download via parallel HTTP Range chunks into a preallocated file (`--chunked`, default on); falls back to single stream when the server ignores arbitrary Range offsets.
   - Resume: chunked mode skips the already-downloaded prefix; failed chunk jobs truncate the file back to the verified contiguous prefix.
   - A no-progress watchdog aborts attempts whose body stalls for 60 s, then retries/resumes; final byte count is verified against the server-declared size (truncated transfers are retried, not reported as success).
   - One failing file no longer aborts the bundle (continue-on-error, aggregated report at the end).
   - New flags on `download` and `bulk-download`: `--concurrency` (default 4), `--chunked` (default true).
