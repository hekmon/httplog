package httplog

import (
	"context"
	"log/slog"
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
	// DefaultSanitizeHeaders is the default list of headers to sanitize in the debug log.
	DefaultSanitizeHeaders = []string{"Authorization"}
)

// Logger is a HTTP request/response logging utility.
// It wraps a slog.Logger and provides additional functionality for logging HTTP requests and responses.
// Instanciate with New().
type Logger struct {
	slogger  *slog.Logger
	requests atomic.Uint64
	conf     Config
}

type Config struct {
	BodyMaxRead          int64      // if < 0, default DefaultBodyMaxRead is used
	RequestDumpLogLevel  slog.Level // warning: log level 0 is Info, see slog.LevelInfo
	ResponseDumpLogLevel slog.Level // warning: log level 0 is Info, see slog.LevelInfo
	SanitizeHeaders      []string   // if nil, default DefaultSanitizeHeaders is used. If empty, no headers are sanitized.
}

// New creates a new HTTP request/response logging utility.
// conf is optional. If nil, the default values are used.
func New(logger *slog.Logger, conf *Config) (l *Logger) {
	if logger == nil {
		return
	}
	if conf == nil {
		conf = &Config{
			RequestDumpLogLevel:  DefaultRequestDumpLogLevel,
			ResponseDumpLogLevel: DefaultResponseDumpLogLevel,
			SanitizeHeaders:      DefaultSanitizeHeaders,
			BodyMaxRead:          DefaultBodyMaxRead,
		}
	} else {
		if conf.BodyMaxRead < 0 {
			conf.BodyMaxRead = DefaultBodyMaxRead
		}
		if conf.SanitizeHeaders == nil {
			conf.SanitizeHeaders = DefaultSanitizeHeaders
		}
	}
	return &Logger{
		slogger: logger,
		conf:    *conf,
	}
}

// TotalRequests returns the number of requests that went thru the logger.
// Inflight requests are also taking into account.
func (l *Logger) TotalRequests() uint64 {
	return l.requests.Load()
}

func GetReqIDSLogAttr(reqCtx context.Context) slog.Attr {
	// Retreive the request ID from context inserted by the log middleware and return it as a slog.Attr
	return slog.Uint64(ReqIDKeyName, reqCtx.Value(ReqIDKey).(uint64))
}
