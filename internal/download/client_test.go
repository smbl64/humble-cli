package download

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestGetContentLengthBoundedByMetadataTimeout pins the fix for the lost
// 10 s metadata timeout: HEAD is refused (405), the GET fallback answers
// with an endless drip body, and GetContentLength must return (with an
// error) in bounded time instead of hanging in the connection-reuse drain.
func TestGetContentLengthBoundedByMetadataTimeout(t *testing.T) {
	oldMT, oldDT := metadataTimeout, drainTimeout
	metadataTimeout, drainTimeout = 300*time.Millisecond, 300*time.Millisecond
	defer func() { metadataTimeout, drainTimeout = oldMT, oldDT }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// Endless chunked drip: never completes, always "progressing".
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "x%d", i%10); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	start := time.Now()
	_, err := GetContentLength(srv.URL)
	d := time.Since(start)
	if err == nil {
		t.Fatal("expected an error from the drip server")
	}
	if d > 3*time.Second {
		t.Errorf("GetContentLength took %v; metadata exchange must be bounded by metadataTimeout", d)
	}
}

// TestDrainWatchdogUnblocksStalledBody pins drainAndClose's watchdog: a
// response body that sends headers then stops forever must not block the
// caller. Uses a raw connection so there is no normal completion path.
func TestDrainWatchdogUnblocksStalledBody(t *testing.T) {
	oldDT := drainTimeout
	drainTimeout = 300 * time.Millisecond
	defer func() { drainTimeout = oldDT }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		// Consume the request before answering: writing first races with
		// the client's writeLoop and net/http rejects the response as
		// unsolicited on an idle channel (seen on macOS CI).
		buf := make([]byte, 0, 512)
		probe := make([]byte, 1)
		for len(buf) < 8192 {
			n, rerr := c.Read(probe)
			if n > 0 {
				buf = append(buf, probe[0])
				if bytes.HasSuffix(buf, []byte("\r\n\r\n")) {
					break
				}
			}
			if rerr != nil {
				return
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1000000\r\n\r\nhead")
		// then stall: no more bytes, never close
		time.Sleep(5 * time.Second)
	}()

	resp, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	drainAndClose(resp)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("drainAndClose blocked %v; watchdog must close stalled bodies", d)
	}
}
