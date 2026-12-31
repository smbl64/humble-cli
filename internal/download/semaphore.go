package download

// Semaphore is a counting semaphore over in-flight HTTP body streams. The
// download queue creates one per bundle run sized by --concurrency; every
// single-stream download and every range chunk holds a token while it
// transfers, so the total number of open streams stays bounded no matter
// how files and chunks interleave.
type Semaphore struct {
	tokens chan struct{}
}

// NewSemaphore returns a semaphore with capacity n (minimum 1).
func NewSemaphore(n int) *Semaphore {
	if n < 1 {
		n = 1
	}
	return &Semaphore{tokens: make(chan struct{}, n)}
}

// Acquire blocks until a token is available.
func (s *Semaphore) Acquire() {
	s.tokens <- struct{}{}
}

// TryAcquire takes a token only if one is free right now. Chunked downloads
// use it for extra connections: if the budget is busy they keep working on
// the token they already hold, which guarantees progress.
func (s *Semaphore) TryAcquire() bool {
	select {
	case s.tokens <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release returns a token. Releasing more than acquired panics via the
// channel close semantics never happening; it simply unblocks an acquirer.
func (s *Semaphore) Release() {
	<-s.tokens
}
