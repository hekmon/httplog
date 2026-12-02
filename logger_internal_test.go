package httplog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestNewDoesNotModifyConfig(t *testing.T) {
	conf := &Config{
		BodyMaxRead:          0,
		RequestDumpLogLevel:  slog.LevelInfo,
		ResponseDumpLogLevel: slog.LevelInfo,
		SanitizeHeaders:      []string{"x-api-key"},
	}
	logger := New(slog.New(slog.NewTextHandler(io.Discard, nil)), conf)

	if conf.BodyMaxRead != 0 {
		t.Fatalf("caller's BodyMaxRead was changed to %d", conf.BodyMaxRead)
	}
	if conf.RequestDumpLogLevel != slog.LevelInfo {
		t.Fatalf("caller's RequestDumpLogLevel was changed to %v", conf.RequestDumpLogLevel)
	}
	if conf.ResponseDumpLogLevel != slog.LevelInfo {
		t.Fatalf("caller's ResponseDumpLogLevel was changed to %v", conf.ResponseDumpLogLevel)
	}
	if len(conf.SanitizeHeaders) != 1 || conf.SanitizeHeaders[0] != "x-api-key" {
		t.Fatalf("caller's SanitizeHeaders was changed to %v", conf.SanitizeHeaders)
	}
	if len(logger.conf.SanitizeHeaders) != 1 || logger.conf.SanitizeHeaders[0] != "X-Api-Key" {
		t.Fatalf("resolved SanitizeHeaders = %v, want canonicalized header", logger.conf.SanitizeHeaders)
	}
}

func TestNewUsesDefaultLoggerAndHeaders(t *testing.T) {
	logger := New(nil, nil)
	if logger == nil {
		t.Fatal("New returned a nil logger")
	}
	if logger.slogger != slog.Default() {
		t.Fatal("New(nil, ...) did not fall back to slog.Default()")
	}
	if len(logger.conf.SanitizeHeaders) != len(DefaultSanitizeHeaders) {
		t.Fatalf("SanitizeHeaders = %v, want %v", logger.conf.SanitizeHeaders, DefaultSanitizeHeaders)
	}
}

func TestDefaultConfigMatchesNewNil(t *testing.T) {
	want := DefaultConfig()
	logger := New(nil, nil)
	if !reflect.DeepEqual(logger.conf, want) {
		t.Fatalf("New(nil, nil) config = %+v, want %+v", logger.conf, want)
	}
}

func TestDefaultConfigClonesHeaders(t *testing.T) {
	first := DefaultConfig()
	second := DefaultConfig()
	if len(first.SanitizeHeaders) == 0 {
		t.Fatal("DefaultConfig has no sanitized headers")
	}
	first.SanitizeHeaders[0] = "X-Changed"
	if second.SanitizeHeaders[0] == "X-Changed" {
		t.Fatal("DefaultConfig returned an aliased SanitizeHeaders slice")
	}
}

func TestDefaultSanitizeHeadersRedactsSensitiveHeaders(t *testing.T) {
	logger := New(nil, nil)
	for _, header := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		headers := logger.sanitizeHeaders(http.Header{http.CanonicalHeaderKey(header): {"secret"}})
		if got := headers.Get(header); got != "<redacted>" {
			t.Fatalf("%s = %q, want <redacted>", header, got)
		}
	}
}

func TestSanitizeHeadersIsCaseInsensitive(t *testing.T) {
	logger := New(slog.New(slog.NewTextHandler(io.Discard, nil)), &Config{
		SanitizeHeaders: []string{"x-api-key"},
	})
	headers := http.Header{
		"X-Api-Key": {"secret"},
		"Accept":    {"text/plain"},
	}
	sanitized := logger.sanitizeHeaders(headers)
	if got := sanitized.Get("X-Api-Key"); got != "<redacted>" {
		t.Fatalf("X-Api-Key = %q, want <redacted>", got)
	}
	if got := sanitized.Get("Accept"); got != "text/plain" {
		t.Fatalf("Accept = %q, want text/plain", got)
	}
}

func TestGetReqIDSLogAttrWithoutRequestID(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"empty": context.Background(),
		"nil":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			if attr := GetReqIDSLogAttr(ctx); attr.Key != "" {
				t.Fatalf("attr = %v, want an empty slog.Attr", attr)
			}
		})
	}
}

func TestIsUpgradeRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"nil request", nil, false},
		{"upgrade header", &http.Request{Header: http.Header{"Upgrade": {"websocket"}}}, true},
		{"connection header", &http.Request{Header: http.Header{"Connection": {"keep-alive, Upgrade"}}}, true},
		{"no upgrade", &http.Request{Header: http.Header{"Connection": {"keep-alive"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUpgradeRequest(tc.r); got != tc.want {
				t.Fatalf("isUpgradeRequest = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTotalRequests(t *testing.T) {
	logger := New(nil, nil)
	if got := logger.TotalRequests(); got != 0 {
		t.Fatalf("TotalRequests = %d, want 0", got)
	}
	logger.LogFunc(func(http.ResponseWriter, *http.Request) {})(
		httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got := logger.TotalRequests(); got != 1 {
		t.Fatalf("TotalRequests = %d, want 1", got)
	}
}
