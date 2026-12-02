// Package catcherflusher provides a ResponseWriter wrapper that captures the
// response status, body and size, and forwards optional Flush, Hijack and
// ReadFrom operations to the underlying writer.
package catcherflusher

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
)

// StreamingContentTypes is a list of content types that are considered
// to be streaming. If the content type of a ResponseWriter is in this list,
// WriteHeader and any subsequent Write calls will be flushed directly to the client.
//
// Configure this before serving requests; it is a global and is not safe to
// mutate while requests are in flight.
var StreamingContentTypes = []string{
	"text/event-stream",
	"application/x-ndjson",
}

// NewResponseWriter returns a new ResponseWriter that wraps the provided
// http.ResponseWriter. It will capture the HTTP response code and also capture
// all writes if captureBody is set to true. The captured body is not limited.
// It returns nil if w is nil.
func NewResponseWriter(w http.ResponseWriter, captureBody bool) *ResponseWriter {
	return newResponseWriter(w, captureBody, -1)
}

// NewResponseWriterWithLimit is like NewResponseWriter but caps the captured
// response body at bodyMaxRead bytes. A negative bodyMaxRead means no limit.
// With bodyMaxRead == 0 nothing is captured, and GetBodyTruncated returns true
// on the first non-empty write. Note that bodyMaxRead only applies when
// captureBody is true. It returns nil if w is nil.
func NewResponseWriterWithLimit(w http.ResponseWriter, captureBody bool, bodyMaxRead int64) *ResponseWriter {
	return newResponseWriter(w, captureBody, bodyMaxRead)
}

func newResponseWriter(w http.ResponseWriter, captureBody bool, bodyMaxRead int64) (rw *ResponseWriter) {
	if w == nil {
		return
	}
	rw = &ResponseWriter{
		wrapped:     w,
		controller:  http.NewResponseController(w),
		bodyMaxRead: bodyMaxRead,
	}
	if captureBody {
		rw.body = new(bytes.Buffer)
	}
	return
}

// ResponseWriter is a wrapper around http.ResponseWriter that captures the
// response code and body. It also provides auto-flushing of the underlying
// writer if the content type is in the StreamingContentTypes list.
//
// It advertises http.Flusher, http.Hijacker and io.ReaderFrom unconditionally.
// If the underlying writer does not support flushing or hijacking, FlushError
// and Hijack return an error wrapping http.ErrNotSupported; ReadFrom falls back
// to Write. Code that type-asserts optional interfaces therefore sees them as
// implemented even when the underlying writer, e.g. HTTP/2, does not support
// them.
//
// Like http.ResponseWriter itself, ResponseWriter is not safe for concurrent
// use. Callers must serialize Write, WriteHeader and Flush calls.
type ResponseWriter struct {
	wrapped       http.ResponseWriter
	controller    *http.ResponseController
	code          int
	body          *bytes.Buffer
	bodyMaxRead   int64
	bodyTruncated bool
	size          int64
	autoFlush     bool
	hijacked      bool
}

// GetResponseCode returns the HTTP response code that was written to the
// underlying http.ResponseWriter. It returns 0 until a final status is seen (no
// write yet, only 1xx responses, or hijacked before a status). Only the first
// final status is kept, and a successful FlushError records a provisional 200.
func (rw *ResponseWriter) GetResponseCode() int {
	return rw.code
}

// GetResponseSize returns the number of bytes written to the underlying
// http.ResponseWriter.
func (rw *ResponseWriter) GetResponseSize() int64 {
	return rw.size
}

// GetBody returns the body that was written to the underlying
// http.ResponseWriter. Note that captureBody must be set to true when
// creating the ResponseWriter for the body to be captured. The returned slice
// aliases the internal buffer and is only valid until the next write.
func (rw *ResponseWriter) GetBody() []byte {
	if rw.body == nil {
		return nil
	}
	return rw.body.Bytes()
}

// GetBodyTruncated returns true if the captured body was truncated because it
// exceeded the configured maximum number of bytes to read.
func (rw *ResponseWriter) GetBodyTruncated() bool {
	return rw.bodyTruncated
}

// IsHijacked returns true if the underlying connection has been hijacked.
func (rw *ResponseWriter) IsHijacked() bool {
	return rw.hijacked
}

/*
	Implements http.ResponseWriter
*/

// Header returns the header map that will be sent by
// [ResponseWriter.WriteHeader]. The [Header] map also is the mechanism with which
// [Handler] implementations can set HTTP trailers.
//
// Changing the header map after a call to [ResponseWriter.WriteHeader] (or
// [ResponseWriter.Write]) has no effect unless the HTTP status code was of the
// 1xx class or the modified headers are trailers.
//
// There are two ways to set Trailers. The preferred way is to
// predeclare in the headers which trailers you will later
// send by setting the "Trailer" header to the names of the
// trailer keys which will come later. In this case, those
// keys of the Header map are treated as if they were
// trailers. See the example. The second way, for trailer
// keys not known to the [Handler] until after the first [ResponseWriter.Write],
// is to prefix the [Header] map keys with the [TrailerPrefix]
// constant value.
//
// To suppress automatic response headers (such as "Date"), set
// their value to nil.
func (rw *ResponseWriter) Header() http.Header {
	return rw.wrapped.Header()
}

// Write writes the data to the connection as part of an HTTP reply.
//
// If [ResponseWriter.WriteHeader] has not yet been called, Write calls
// WriteHeader(http.StatusOK) before writing the data. If the Header
// does not contain a Content-Type line, Write adds a Content-Type set
// to the result of passing the initial 512 bytes of written data to
// [DetectContentType]. Additionally, if the total size of all written
// data is under a few KB and there are no Flush calls, the
// Content-Length header is added automatically.
//
// Depending on the HTTP protocol version and the client, calling
// Write or WriteHeader may prevent future reads on the
// Request.Body. For HTTP/1.x requests, handlers should read any
// needed request body data before writing the response. Once the
// headers have been flushed (due to either an explicit Flusher.Flush
// call or writing enough data to trigger a flush), the request body
// may be unavailable. For HTTP/2 requests, the Go HTTP server permits
// handlers to continue to read the request body while concurrently
// writing the response. However, such behavior may not be supported
// by all HTTP/2 clients. Handlers should read before writing if
// possible to maximize compatibility.
func (rw *ResponseWriter) Write(data []byte) (int, error) {
	if rw.hijacked {
		return 0, http.ErrHijacked
	}
	if rw.code == 0 {
		// wrapped write will do it itself on the wrapped response if we don't
		// but we won't know about it: let's do it ourself.
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.wrapped.Write(data)
	if n > 0 {
		rw.captureBody(data[:n])
	}
	rw.size += int64(n)
	if rw.autoFlush {
		_ = rw.flushError()
	}
	return n, err
}

// ReadFrom implements io.ReaderFrom. When body capture and auto-flushing are
// disabled it delegates to the underlying io.ReaderFrom (which may use sendfile
// for *os.File sources). Otherwise it goes through Write so that capture,
// response size accounting and streaming flushes stay consistent.
func (rw *ResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if rw.hijacked {
		return 0, http.ErrHijacked
	}
	if rw.code == 0 {
		rw.WriteHeader(http.StatusOK)
	}
	if rw.body == nil && !rw.autoFlush {
		if readerFrom, ok := rw.wrapped.(io.ReaderFrom); ok {
			n, err := readerFrom.ReadFrom(src)
			rw.size += n
			return n, err
		}
	}
	// Hide the ReadFrom method from io.Copy to avoid infinite recursion and to
	// make sure every chunk goes through Write.
	return io.Copy(struct{ io.Writer }{rw}, src)
}

func (rw *ResponseWriter) captureBody(data []byte) {
	if rw.body == nil || len(data) == 0 {
		return
	}
	if rw.bodyMaxRead < 0 {
		rw.body.Write(data)
		return
	}
	remaining := rw.bodyMaxRead - int64(rw.body.Len())
	if remaining <= 0 {
		rw.bodyTruncated = true
		return
	}
	if int64(len(data)) > remaining {
		rw.body.Write(data[:remaining])
		rw.bodyTruncated = true
		return
	}
	rw.body.Write(data)
}

// WriteHeader sends an HTTP response header with the provided
// status code.
//
// If WriteHeader is not called explicitly, the first call to Write
// will trigger an implicit WriteHeader(http.StatusOK).
// Thus explicit calls to WriteHeader are mainly used to
// send error codes or 1xx informational responses.
//
// The provided code must be a valid HTTP 1xx-5xx status code.
// Any number of 1xx headers may be written, followed by at most
// one 2xx-5xx header. 1xx headers are sent immediately, but 2xx-5xx
// headers may be buffered. Use the Flusher interface to send
// buffered data. The header map is cleared when 2xx-5xx headers are
// sent, but not with 1xx headers.
//
// The server will automatically send a 100 (Continue) header
// on the first read from the request body if the request has
// an "Expect: 100-continue" header.
//
// If the content type is one of StreamingContentTypes, the response is flushed
// after WriteHeader and after each Write. Flushing goes through
// http.ResponseController, so writers that only expose Unwrap are supported too.
func (rw *ResponseWriter) WriteHeader(statusCode int) {
	if rw.hijacked {
		return
	}
	if rw.code != 0 {
		// Keep the first final status for logging. Forward every later call,
		// including informational responses, so net/http and outer wrappers see
		// the full sequence and can report misplaced calls.
		rw.wrapped.WriteHeader(statusCode)
		return
	}
	// Forward and save the status code. Read the content type before forwarding,
	// in case the wrapped writer replaces its header map during WriteHeader.
	streaming := rw.isStreamingContentType()
	rw.wrapped.WriteHeader(statusCode)
	// Informational responses (except 101 Switching Protocols) do not finalize
	// the response. Keep waiting for the final status code so that the logged
	// code and streaming detection use the real response headers.
	if statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		return
	}
	rw.code = statusCode
	// Detect content types that are streaming and require flushing. Note that
	// flushing is attempted through http.ResponseController, so writers that
	// only expose Unwrap are supported as well.
	rw.autoFlush = streaming
	if rw.autoFlush {
		_ = rw.flushError()
	}
}

func (rw *ResponseWriter) isStreamingContentType() bool {
	responseContentType := strings.ToLower(rw.Header().Get("Content-Type"))
	for _, ct := range StreamingContentTypes {
		if strings.HasPrefix(responseContentType, strings.ToLower(ct)) {
			return true
		}
	}
	return false
}

/*
	Implements http.Flusher
*/

// Flush sends any buffered data to the client. It implements http.Flusher, so
// its error cannot be returned; use FlushError to detect an unsupported writer.
//
// Note that flush is automatically called by Write and WriteHeader methods
// if the content type of the response is one of StreamingContentTypes.
func (rw *ResponseWriter) Flush() {
	_ = rw.FlushError()
}

// FlushError sends any buffered data to the client and reports whether the
// underlying writer supports flushing. It follows the Unwrap chain via
// http.ResponseController, returning an error wrapping http.ErrNotSupported when
// no writer in the chain supports flushing.
//
// A successful flush with no final status records a provisional 200, matching
// net/http's own writer. An intermediate writer whose Flush succeeds without
// actually sending headers can make this provisional status differ from the
// final wire status.
func (rw *ResponseWriter) FlushError() error {
	if rw.hijacked {
		return http.ErrHijacked
	}
	err := rw.flushError()
	if err == nil && rw.code == 0 {
		// A successful flush committed an implicit 200 in net/http. Mirror it
		// after the flush so a failed flush has no response side effects.
		rw.code = http.StatusOK
		rw.autoFlush = rw.isStreamingContentType()
	}
	return err
}

func (rw *ResponseWriter) flushError() error {
	return rw.controller.Flush()
}

/*
	Implements http.Hijacker
*/

// Hijack lets the caller take over the connection. It delegates through
// http.ResponseController, so writers that only expose Unwrap are supported,
// and records that the connection was hijacked. It returns an error wrapping
// http.ErrNotSupported if no writer in the chain is an http.Hijacker.
func (rw *ResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := rw.controller.Hijack()
	if err == nil {
		rw.hijacked = true
	}
	return conn, brw, err
}

/*
	Implements interface{ Unwrap() http.ResponseWriter }, used by
	http.ResponseController.
*/

// Unwrap returns the underlying http.ResponseWriter, allowing
// http.ResponseController to reach optional interfaces (Flush, Hijack,
// SetReadDeadline, SetWriteDeadline, EnableFullDuplex, ...) implemented by it.
func (rw *ResponseWriter) Unwrap() http.ResponseWriter {
	return rw.wrapped
}
