package download

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestContentRangeTotal(t *testing.T) {
	cases := []struct {
		value string
		total int64
		ok    bool
	}{
		{"bytes 0-999/1000", 1000, true},
		{"bytes 1000-1999/10000", 10000, true},
		{"bytes */5000", 5000, true},
		{"bytes 0-1", 0, false},
		{"", 0, false},
		{"bytes 0-1/abc", 0, false},
	}
	for _, tc := range cases {
		got, ok := contentRangeTotal(tc.value)
		if ok != tc.ok || (ok && got != tc.total) {
			t.Errorf("contentRangeTotal(%q) = (%d,%v), want (%d,%v)", tc.value, got, ok, tc.total, tc.ok)
		}
	}
}

func TestResponseTotal(t *testing.T) {
	full := &http.Response{StatusCode: http.StatusOK, ContentLength: 80}
	if got := responseTotal(full, 20); got != 100 {
		t.Errorf("200 with 20 on disk: got %d, want 100", got)
	}
	part := &http.Response{
		StatusCode:    http.StatusPartialContent,
		ContentLength: 30,
		Header:        http.Header{"Content-Range": []string{"bytes 20-49/100"}},
	}
	if got := responseTotal(part, 20); got != 100 {
		t.Errorf("206: got %d, want 100", got)
	}
	unknown := &http.Response{StatusCode: http.StatusOK, ContentLength: -1}
	if got := responseTotal(unknown, 0); got != -1 {
		t.Errorf("no length: got %d, want -1 (trust EOF)", got)
	}
}

func TestStreamCopyWatchdogAbortsStalledBody(t *testing.T) {
	// A body that delivers one chunk and then blocks forever must be
	// killed by the watchdog (which closes the body, unblocking the read)
	// with a stalledError, not hang the copy.
	body := newStalledBody()
	start := time.Now()
	n, err := streamCopy(io.Discard, body, 200*time.Millisecond, nil)
	if err == nil {
		t.Fatal("expected stalled error, got nil")
	}
	var se *stalledError
	if !asStalled(err, &se) {
		t.Fatalf("error = %v, want *stalledError", err)
	}
	if n != 5 {
		t.Errorf("bytes before stall = %d, want 5", n)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("stall detected in %v, want ~200ms", elapsed)
	}
}

// stalledBody mimics http.Response.Body semantics: delivers 5 bytes, then
// Read blocks until Close (which unblocks it with an error).
type stalledBody struct {
	closed chan struct{}
	once   sync.Once
	sent   bool
}

func newStalledBody() *stalledBody {
	return &stalledBody{closed: make(chan struct{})}
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		copy(p, []byte("hello"))
		return 5, nil
	}
	<-b.closed
	return 0, errors.New("http: read on closed response body")
}

func (b *stalledBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func asStalled(err error, target **stalledError) bool {
	se, ok := err.(*stalledError)
	if ok {
		*target = se
	}
	return ok
}

func TestStreamCopyProgress(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	var got atomic.Int64
	n, err := streamCopy(io.Discard, io.NopCloser(bytes.NewReader(data)), 0, func(c int) { got.Add(int64(c)) })
	if err != nil || n != 1000 || got.Load() != 1000 {
		t.Fatalf("copy n=%d progress=%d err=%v, want 1000/1000/nil", n, got.Load(), err)
	}
}
