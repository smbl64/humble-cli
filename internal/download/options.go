package download

import "time"

// Package-level defaults, kept as constants so behaviour is easy to pin in
// tests and callers can override everything through Options.
const (
	// DefaultMaxAttempts is how many times a file download is attempted.
	DefaultMaxAttempts = 3
	// DefaultStallTimeout aborts an attempt when the response body makes no
	// progress for this long. Without it a dead-but-open connection hangs
	// forever and (in sequential mode) blocks the whole bundle.
	DefaultStallTimeout = 60 * time.Second
	// DefaultChunkSize is the byte size of each range chunk in chunked mode.
	DefaultChunkSize = 16 << 20 // 16 MiB
	// DefaultChunkThreshold is the minimum file size worth chunking. Small
	// files gain nothing from multi-connection downloads.
	DefaultChunkThreshold = 100 << 20 // 100 MiB
)

// Options tunes a single DownloadFile call. Use DefaultOptions as the base;
// zero fields are normalized to package defaults by normalized().
type Options struct {
	// Chunked enables multi-connection range downloads for files whose size
	// is at least ChunkThreshold. Falls back to a single stream when the
	// server does not honor arbitrary Range requests.
	Chunked bool
	// ChunkThreshold overrides DefaultChunkThreshold when > 0.
	ChunkThreshold uint64
	// ChunkSize overrides DefaultChunkSize when > 0.
	ChunkSize uint64
	// StallTimeout overrides DefaultStallTimeout when > 0.
	StallTimeout time.Duration
	// MaxAttempts overrides DefaultMaxAttempts when > 0.
	MaxAttempts int
	// Sem gates the total number of in-flight HTTP body streams shared
	// across files (nil = unlimited, with a local cap on chunk fan-out).
	// Each single-stream transfer and each range chunk holds one token for
	// the duration of its transfer, so total streams never exceed the
	// budget no matter how files and chunks interleave.
	Sem *Semaphore
	// Quiet suppresses per-file progress bars and completion lines; the
	// caller (the download queue) prints one aggregated line per file.
	Quiet bool
}

// DefaultOptions returns the settings used by DownloadFile.
func DefaultOptions() Options {
	return Options{
		Chunked:        true,
		ChunkThreshold: DefaultChunkThreshold,
		ChunkSize:      DefaultChunkSize,
		StallTimeout:   DefaultStallTimeout,
		MaxAttempts:    DefaultMaxAttempts,
	}
}

func (o Options) normalized() Options {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.ChunkSize <= 0 {
		o.ChunkSize = DefaultChunkSize
	}
	if o.ChunkThreshold == 0 {
		o.ChunkThreshold = DefaultChunkThreshold
	}
	if o.StallTimeout == 0 {
		o.StallTimeout = DefaultStallTimeout
	}
	return o
}
