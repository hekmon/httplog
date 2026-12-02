package httplog

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hekmon/httplog/v3/catcherflusher"
)

// ReqIDType is a custom type for storing a unique ID for each HTTP request within the request context.
type ReqIDType string

const (
	// ReqIDKey is a reference key to store a unique ID for each HTTP request within the context.
	// Use it to retrieve the unique ID of a HTTP request in the wrapped handler from the request context.
	ReqIDKey ReqIDType = "reqid"
	// ReqIDKeyName is a reference slog key name that you can use to be consistent on how the key should be named.
	ReqIDKeyName string = "request_id"
)

// Log is a HTTP middleware that logs HTTP requests and responses. Use it to decorate your actual http handlers.
// Request and response bodies are dumped only when Debug is enabled and the configured dump gate level is enabled.
func (l *Logger) Log(next http.Handler) http.Handler {
	return l.LogFunc(next.ServeHTTP)
}

// LogFunc is a HTTP middleware that logs HTTP requests and responses. Use it to decorate your actual http func handlers.
// Request and response bodies are dumped only when Debug is enabled and the configured dump gate level is enabled.
func (l *Logger) LogFunc(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Generate a unique ID for this request and make it available to all
		// callbacks, including ExtraAttrs.
		reqID := l.requests.Add(1)
		r = r.WithContext(context.WithValue(r.Context(), ReqIDKey, reqID))
		logger := l.slogger.With(slog.Uint64(ReqIDKeyName, reqID))
		// Attributes describing the request, reused by the single line mode.
		// Snapshot them before ExtraAttrs runs so a panic in that callback still
		// produces a traceable end line. Only clone headers when a line will use
		// them, or when ExtraAttrs could panic.
		var requestAttrs []slog.Attr
		if l.conf.SingleLine || l.conf.ExtraAttrs != nil || l.conf.StatusLevel != nil || logger.Handler().Enabled(r.Context(), slog.LevelInfo) {
			requestAttrs = l.requestAttrs(r)
		}
		// Prepare the response catcher and register the deferred end line before
		// user callbacks, body reading or the wrapped handler, so every request
		// gets an end line even if ExtraAttrs or the handler panics.
		captureResponseBody := l.dumpEnabled(r.Context(), logger.Handler(), l.conf.ResponseDumpLogLevel)
		flusherCatcher := catcherflusher.NewResponseWriterWithLimit(w, captureResponseBody, l.conf.BodyMaxRead)
		completed := false
		requestLogged := false
		defer func() {
			// A panic or runtime.Goexit leaves completed false; the end line is
			// still emitted and marked aborted. Panics propagate unchanged.
			l.logHandled(r.Context(), logger, start, flusherCatcher, r, !completed, requestLogged, requestAttrs)
			l.logResponseBody(r.Context(), logger, flusherCatcher, captureResponseBody)
		}()
		// Add user supplied per-request attributes to every log line.
		if l.conf.ExtraAttrs != nil {
			logger = logger.With(attrsToArgs(l.conf.ExtraAttrs(r))...)
		}
		// Log the request
		if !l.conf.SingleLine && len(requestAttrs) > 0 && logger.Handler().Enabled(r.Context(), slog.LevelInfo) {
			logger.InfoContext(r.Context(), "HTTP request received", attrsToArgs(requestAttrs)...)
			requestLogged = true
		}
		// If dump is enabled, try to log body up to a certain size. BodyMaxRead
		// 0 disables body handling entirely, and dumps require Debug to be
		// enabled as well as the configured gate level.
		if r.ContentLength > 0 && r.Body != nil && l.dumpEnabled(r.Context(), logger.Handler(), l.conf.RequestDumpLogLevel) {
			if r.ContentLength <= l.conf.BodyMaxRead {
				// Read body
				var bodyBuffer bytes.Buffer
				_, readErr := io.CopyN(&bodyBuffer, r.Body, l.conf.BodyMaxRead)
				if readErr != nil && readErr != io.EOF {
					// Dumping the body is best effort: log the failure but let the
					// handler decide what to do with the body/error.
					logger.WarnContext(r.Context(), "Failed to read body",
						slog.String("host", r.Host),
						slog.String("method", r.Method),
						slog.String("URI", r.URL.RequestURI()),
						slog.String("client", r.RemoteAddr),
						slog.Any("headers", l.sanitizeHeaders(r.Header)),
						slog.String("error", readErr.Error()),
					)
				} else {
					logger.DebugContext(r.Context(), "HTTP request body",
						slog.String("body", bodyBuffer.String()),
					)
				}
				// Make the bytes that were read available again, followed by
				// whatever is left in the original body. The server closes the
				// original body, so keep its Close implementation.
				r.Body = &multiReadCloser{
					Reader: io.MultiReader(&bodyBuffer, r.Body),
					closer: r.Body,
				}
			} else {
				logger.DebugContext(r.Context(), "HTTP request body",
					slog.String("skipped", fmt.Sprintf("body exceeds max debug size of %d", l.conf.BodyMaxRead)),
				)
			}
		}
		next.ServeHTTP(flusherCatcher, r)
		completed = true
	})
}

type multiReadCloser struct {
	io.Reader
	closer io.Closer
}

func (m *multiReadCloser) Close() error {
	if m.closer == nil {
		return nil
	}
	return m.closer.Close()
}

func (l *Logger) requestAttrs(r *http.Request) []slog.Attr {
	return []slog.Attr{
		slog.String("host", r.Host),
		slog.String("method", r.Method),
		slog.String("URI", r.URL.RequestURI()),
		slog.String("client", r.RemoteAddr),
		slog.Any("headers", l.sanitizeHeaders(r.Header)),
	}
}

func (l *Logger) logHandled(ctx context.Context, logger *slog.Logger, start time.Time, rw *catcherflusher.ResponseWriter, r *http.Request, aborted, requestLogged bool, requestAttrs []slog.Attr) {
	code := rw.GetResponseCode()
	hijacked := rw.IsHijacked()
	attrs := make([]slog.Attr, 0, len(requestAttrs)+8)
	if l.conf.SingleLine || !requestLogged {
		attrs = append(attrs, requestAttrs...)
	}
	if hijacked {
		// A protocol upgrade (e.g. WebSocket) hijacks the connection before the
		// proxy writes the 101 status line directly to it. If no code was seen,
		// infer it from the request. This is a best-effort guess: a hijacked
		// request carrying an Upgrade header is reported as 101 even if the
		// handler wrote a different response itself.
		if code == 0 && isUpgradeRequest(r) {
			code = http.StatusSwitchingProtocols
		}
		if code != 0 {
			attrs = append(attrs,
				slog.Int("response_code", code),
				slog.String("response_status", http.StatusText(code)),
			)
		}
		attrs = append(attrs, slog.Bool("hijacked", true))
	} else {
		if code == 0 && !aborted {
			// net/http sends a 200 when the handler finishes without writing.
			code = http.StatusOK
		}
		if code != 0 {
			attrs = append(attrs,
				slog.Int("response_code", code),
				slog.String("response_status", http.StatusText(code)),
			)
		}
	}
	if aborted {
		attrs = append(attrs, slog.Bool("aborted", true))
	}
	if l.conf.ResponseSize {
		attrs = append(attrs, slog.Int64("response_size", rw.GetResponseSize()))
	}
	attrs = append(attrs, slog.Duration("response_time", time.Since(start)))
	level, statusLevelPanicked := statusLogLevel(l.conf.StatusLevel, code)
	if statusLevelPanicked {
		attrs = append(attrs, slog.Bool("status_level_panic", true))
	}
	logger.Log(ctx, level, "HTTP request handled", attrsToArgs(attrs)...)
}

func statusLogLevel(fn func(int) slog.Level, code int) (level slog.Level, panicked bool) {
	level = slog.LevelInfo
	if fn == nil {
		return
	}
	defer func() {
		// A broken StatusLevel callback must not replace a handler panic that is
		// already unwinding. Record it on the end line instead.
		if recover() != nil {
			level = slog.LevelInfo
			panicked = true
		}
	}()
	return fn(code), false
}

func (l *Logger) dumpEnabled(ctx context.Context, handler slog.Handler, gate slog.Level) bool {
	return l.conf.BodyMaxRead > 0 &&
		handler.Enabled(ctx, gate) &&
		handler.Enabled(ctx, slog.LevelDebug)
}

func (l *Logger) logResponseBody(ctx context.Context, logger *slog.Logger, rw *catcherflusher.ResponseWriter, captureBody bool) {
	if !captureBody || rw.IsHijacked() {
		// Capture was disabled when the request started, or the response no
		// longer belongs to the HTTP server.
		return
	}
	if !l.dumpEnabled(ctx, logger.Handler(), l.conf.ResponseDumpLogLevel) {
		return
	}
	body := rw.GetBody()
	if rw.GetBodyTruncated() {
		logger.DebugContext(ctx, "HTTP response",
			slog.String("skipped", fmt.Sprintf("body exceeds max debug size of %d", l.conf.BodyMaxRead)),
			slog.Int64("response_size", rw.GetResponseSize()),
		)
		return
	}
	logger.DebugContext(ctx, "HTTP response",
		slog.String("response_body", string(body)),
		slog.Int64("response_size", rw.GetResponseSize()),
	)
}

func isUpgradeRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	for _, connection := range r.Header.Values("Connection") {
		for _, token := range strings.Split(connection, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func attrsToArgs(attrs []slog.Attr) []any {
	args := make([]any, len(attrs))
	for i, attr := range attrs {
		args[i] = attr
	}
	return args
}

func (l *Logger) sanitizeHeaders(headers http.Header) http.Header {
	// Always snapshot the headers. Callers may keep the returned map in a slog
	// attribute that is formatted later (SingleLine mode or an asynchronous
	// handler), and the request header map can still be mutated by the wrapped
	// handler.
	sanitized := headers.Clone()
	if len(l.conf.SanitizeHeaders) == 0 {
		return sanitized
	}
	for header, values := range sanitized {
		if slices.Contains(l.conf.SanitizeHeaders, http.CanonicalHeaderKey(header)) {
			for i := range values {
				values[i] = "<redacted>"
			}
		}
	}
	return sanitized
}
