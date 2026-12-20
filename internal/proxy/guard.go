package proxy

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// This file holds two small "watchers" that sit between the client and the
// ReverseProxy. They don't change what is sent; they enforce time limits and
// remember what went wrong, so the right side gets the blame.

// clientBody wraps the client's upload.
//
//   - Before each read it gives the client ClientTimeout to send the next
//     piece, so a client that goes silent is cut off.
//   - Silence isn't the only trick: sending 1 byte per second is never
//     silent, yet ties up the connection for days. So after a grace period
//     (ClientTimeout), the upload must also average minUploadRate. A big
//     upload at any real speed, even a weak mobile signal, never hits it.
//   - It remembers read errors. A broken or stalled upload is the CLIENT's
//     fault: without this, the failed forward looked like a broken backend,
//     and a few bad requests could get healthy backends marked down.
type clientBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	timeout time.Duration
	start   time.Time
	total   int64 // bytes received so far

	// The ReverseProxy reads the body in another goroutine, so the error
	// is guarded by a lock.
	mu      sync.Mutex
	failure error
}

func newClientBody(rw http.ResponseWriter, body io.ReadCloser, timeout time.Duration, maxSize int64) *clientBody {
	if maxSize > 0 {
		// Stops reading after maxSize bytes and makes the server close the
		// connection, so a client can't keep pushing data at us.
		body = http.MaxBytesReader(rw, body, maxSize)
	}
	return &clientBody{ReadCloser: body, rc: http.NewResponseController(rw), timeout: timeout, start: time.Now()}
}

// minUploadRate is the slowest average upload speed accepted after the grace
// period, in bytes per second. The same floor as Microsoft's Kestrel server.
const minUploadRate = 240

func (b *clientBody) Read(p []byte) (int, error) {
	if b.timeout > 0 {
		// Two limits, whichever comes first: ClientTimeout of silence from
		// now, or the moment the upload falls below minUploadRate on average
		// (every byte received "earns" 1/240 of a second).
		deadline := time.Now().Add(b.timeout)
		// In float: bytes x 1s overflows an int64 past 9 GB.
		earned := b.start.Add(b.timeout + time.Duration(float64(b.total)/minUploadRate*float64(time.Second)))
		if earned.Before(deadline) {
			deadline = earned
		}
		_ = b.rc.SetReadDeadline(deadline)
	}
	n, err := b.ReadCloser.Read(p)
	b.total += int64(n)
	switch {
	case err == io.EOF:
		// Upload complete: lift the limit. A deadline left behind would end
		// a long download that follows (Go cancels the request when a read
		// on its connection times out).
		if b.timeout > 0 {
			_ = b.rc.SetReadDeadline(time.Time{})
		}
	case err != nil:
		b.mu.Lock()
		if b.failure == nil {
			b.failure = err
		}
		b.mu.Unlock()
	}
	return n, err
}

// err returns the first upload error, if any. Safe on a nil body (no upload).
func (b *clientBody) err() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure
}

// backendBody wraps the backend's answer and remembers if it broke off
// half-way (the backend crashed mid-answer). That used to count as a success.
type backendBody struct {
	io.ReadCloser
	a *attempt
}

func (b *backendBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.a.bodyErr == nil {
		b.a.bodyErr = err
	}
	return n, err
}

// responseWriter wraps the client's side of the answer.
//
//   - Each write gives the client ClientTimeout to accept it. A client that
//     never reads (a "slow read" attack) would otherwise hold a connection,
//     and the backend connection behind it, forever. The limit is only on
//     while a write is under way: over HTTP/2 a deadline is a timer that
//     resets the stream when it fires, even if nothing is being written, so
//     one left on would cut off a slow backend or a quiet live stream.
//   - It records the status and size for the access log.
//
// Unwrap lets Go's ResponseController reach the real writer underneath, so
// flushing (live streams) and hijacking (WebSockets) keep working.
type responseWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
	upgrade bool // a WebSocket: hours of silence are normal, no deadline

	status  int
	bytes   int64
	route   string
	backend string
}

func newResponseWriter(rw http.ResponseWriter, timeout time.Duration, upgrade bool) *responseWriter {
	w := &responseWriter{ResponseWriter: rw, rc: http.NewResponseController(rw), timeout: timeout, upgrade: upgrade}
	// An HTTP/1.1 connection may have been used before, and still carry the
	// deadline its last answer ended with: start this one without it.
	_ = w.rc.SetWriteDeadline(time.Time{})
	return w
}

// limit gives the client ClientTimeout to accept the write that follows.
func (w *responseWriter) limit() {
	if w.timeout > 0 && !w.upgrade {
		_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
	}
}

// unlimit ends the limit once a write is done.
func (w *responseWriter) unlimit() {
	if w.timeout > 0 && !w.upgrade {
		_ = w.rc.SetWriteDeadline(time.Time{})
	}
}

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 { // 1xx are early hints, not the answer
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.limit()
	n, err := w.ResponseWriter.Write(p)
	w.unlimit()
	w.bytes += int64(n)
	return n, err
}

// FlushError sends buffered data now (used for live streams).
func (w *responseWriter) FlushError() error {
	w.limit()
	defer w.unlimit()
	return w.rc.Flush()
}

// Flush is the older form of FlushError, for code that asks for http.Flusher.
func (w *responseWriter) Flush() { _ = w.FlushError() }

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// finish runs when the handler returns: Go still sends the last buffered
// bytes after that, and they get the same time limit. (Over HTTP/2 the
// timer stops by itself when the answer is complete.)
func (w *responseWriter) finish() { w.limit() }
