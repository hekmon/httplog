package httplog

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
)

var (
	// DefaultBodyMaxRead is the default maximum number of bytes a body must have to be logged.
	// Its value is copied in the New() constructor.
	DefaultBodyMaxRead int64 = 10000
	// DefaultRequestDumpLogLevel is the default log level for request dumping.
	// Its value is copied in the New() constructor.
	DefaultRequestDumpLogLevel = slog.LevelDebug
	// DefaultResponseDumpLogLevel is the default log level for response dumping.
	// Its value is copied in the New() constructor.
	DefaultResponseDumpLogLevel = slog.LevelDebug
	// DefaultSanitizeHeaders is the default list of request headers to redact
	// before logging.
	DefaultSanitizeHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie"}
)

// Logger is a HTTP request/response logging utility.
// It wraps a slog.Logger and provides additional functionality for logging HTTP requests and responses.
// Instantiate with New().
//
// Request bodies with an unknown Content-Length (for example chunked bodies or
// many HTTP/2 requests) are not dumped.
type Logger struct {
	slogger  *slog.Logger
	requests atomic.Uint64
	conf     Config
}

// Config configures a Logger. Use New(logger, nil) or DefaultConfig to start
// from the defaults.
type Config struct {
	BodyMaxRead          int64      // if < 0, default DefaultBodyMaxRead is used; 0 disables body handling entirely
	RequestDumpLogLevel  slog.Level // gate for request body dumping; because Debug must also be enabled, only values below slog.LevelDebug can block a dump. Use BodyMaxRead 0 to disable dumping.
	ResponseDumpLogLevel slog.Level // gate for response body dumping; because Debug must also be enabled, only values below slog.LevelDebug can block a dump. Use BodyMaxRead 0 to disable dumping.
	SanitizeHeaders      []string   // if nil, default DefaultSanitizeHeaders is used. If empty, no headers are sanitized. Header names are canonicalized.

	// SingleLine logs a single "HTTP request handled" line per request instead of
	// both a "HTTP request received" and a "HTTP request handled" line. The
	// request attributes are then attached to the handled line.
	SingleLine bool
	// StatusLevel, if set, chooses the log level of the "HTTP request handled"
	// line from the response status code. If nil, slog.LevelInfo is used. The
	// status code can be 0 for an aborted request that never wrote a response,
	// or for a hijacked request that was not recognized as an upgrade.
	StatusLevel func(statusCode int) slog.Level
	// ExtraAttrs, if set, adds the returned attributes to every log line emitted
	// by the middleware for the request. It is called before the wrapped handler;
	// the request context contains the request ID. Avoid keys that collide with
	// built-in attributes such as "request_id", "host", "method", "URI",
	// "client", "headers", "response_code" or "response_status".
	ExtraAttrs func(*http.Request) []slog.Attr
	// ResponseSize adds a response_size attribute (number of bytes written) to
	// the "HTTP request handled" line.
	ResponseSize bool
}

// DefaultConfig returns the default configuration used by New when conf is nil.
// It can be modified and passed to New. The dump levels are gates only: a dump
// happens only when both the gate level and slog.LevelDebug are enabled. Only
// gates below Debug can block a dump; set BodyMaxRead to 0 to disable dumping.
func DefaultConfig() Config {
	conf := Config{
		BodyMaxRead:          DefaultBodyMaxRead,
		RequestDumpLogLevel:  DefaultRequestDumpLogLevel,
		ResponseDumpLogLevel: DefaultResponseDumpLogLevel,
		SanitizeHeaders:      slices.Clone(DefaultSanitizeHeaders),
	}
	for i, header := range conf.SanitizeHeaders {
		conf.SanitizeHeaders[i] = http.CanonicalHeaderKey(header)
	}
	return conf
}

// New creates a new HTTP request/response logging utility.
// conf is optional. If nil, the default values are used. If logger is nil,
// slog.Default() is used.
func New(logger *slog.Logger, conf *Config) *Logger {
	if logger == nil {
		logger = slog.Default()
	}
	resolved := DefaultConfig()
	if conf != nil {
		resolved = *conf
		if resolved.BodyMaxRead < 0 {
			resolved.BodyMaxRead = DefaultBodyMaxRead
		}
		if resolved.SanitizeHeaders == nil {
			resolved.SanitizeHeaders = slices.Clone(DefaultSanitizeHeaders)
		} else {
			resolved.SanitizeHeaders = slices.Clone(resolved.SanitizeHeaders)
		}
		for i, header := range resolved.SanitizeHeaders {
			resolved.SanitizeHeaders[i] = http.CanonicalHeaderKey(header)
		}
	}
	return &Logger{
		slogger: logger,
		conf:    resolved,
	}
}

// TotalRequests returns the number of requests that went through the logger.
// Inflight requests are also taken into account.
func (l *Logger) TotalRequests() uint64 {
	return l.requests.Load()
}

// GetReqIDSLogAttr returns the request ID stored in reqCtx by the log
// middleware as a slog.Attr. If reqCtx has no request ID, it returns an empty
// slog.Attr.
func GetReqIDSLogAttr(reqCtx context.Context) slog.Attr {
	if reqCtx == nil {
		return slog.Attr{}
	}
	id, ok := reqCtx.Value(ReqIDKey).(uint64)
	if !ok {
		return slog.Attr{}
	}
	return slog.Uint64(ReqIDKeyName, id)
}
