package httplog_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hekmon/httplog/v3"
)

// logCapture is a concurrency-safe writer that collects structured log lines.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) entries() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw := strings.TrimSpace(c.buf.String())
	if raw == "" {
		return nil
	}
	var entries []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries
}

func (c *logCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *logCapture) find(msg string) []map[string]any {
	var found []map[string]any
	for _, entry := range c.entries() {
		if entry["msg"] == msg {
			found = append(found, entry)
		}
	}
	return found
}

func (c *logCapture) waitFor(t *testing.T, msg string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if entries := c.find(msg); len(entries) > 0 {
			return entries[len(entries)-1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for log message %q; got %v", msg, c.entries())
	return nil
}

// delayedHandler stores slog records without formatting them, simulating an
// asynchronous or buffering handler that resolves attributes after the request
// handler has run.
type delayedHandler struct {
	mu      *sync.Mutex
	records *[]slog.Record
	attrs   []slog.Attr
}

func newDelayedHandler() *delayedHandler {
	return &delayedHandler{mu: &sync.Mutex{}, records: &[]slog.Record{}}
}

func (h *delayedHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *delayedHandler) Handle(_ context.Context, record slog.Record) error {
	if len(h.attrs) > 0 {
		record.AddAttrs(h.attrs...)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, record.Clone())
	return nil
}

func (h *delayedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	combined := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	combined = append(combined, h.attrs...)
	combined = append(combined, attrs...)
	return &delayedHandler{mu: h.mu, records: h.records, attrs: combined}
}

func (h *delayedHandler) WithGroup(string) slog.Handler { return h }

func (h *delayedHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), (*h.records)...)
}

func newTestLogger(capture *logCapture, level slog.Level, conf *httplog.Config) *httplog.Logger {
	handler := slog.NewJSONHandler(capture, &slog.HandlerOptions{Level: level})
	return httplog.New(slog.New(handler), conf)
}

// quietConfig keeps body dumping disabled for an Info level test logger.
func quietConfig() *httplog.Config {
	return &httplog.Config{
		BodyMaxRead:          httplog.DefaultBodyMaxRead,
		RequestDumpLogLevel:  slog.LevelDebug,
		ResponseDumpLogLevel: slog.LevelDebug,
	}
}

func requireInt(t *testing.T, entry map[string]any, key string, want int) {
	t.Helper()
	got, ok := entry[key].(float64)
	if !ok {
		t.Fatalf("log entry %v has no numeric %q", entry, key)
	}
	if int(got) != want {
		t.Fatalf("log entry %q = %v, want %v", key, got, want)
	}
}

func requireBool(t *testing.T, entry map[string]any, key string, want bool) {
	t.Helper()
	got, ok := entry[key].(bool)
	if !ok {
		t.Fatalf("log entry %v has no boolean %q", entry, key)
	}
	if got != want {
		t.Fatalf("log entry %q = %v, want %v", key, got, want)
	}
}

func webSocketAccept(key string) string {
	h := sha1.New()
	io.WriteString(h, key+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func webSocketBackend(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected websocket upgrade", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "response writer is not an http.Hijacker", http.StatusInternalServerError)
			return
		}
		conn, brw, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("backend hijack: %v", err)
			return
		}
		defer conn.Close()
		io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\n")
		io.WriteString(brw, "Upgrade: websocket\r\n")
		io.WriteString(brw, "Connection: Upgrade\r\n")
		fmt.Fprintf(brw, "Sec-WebSocket-Accept: %s\r\n\r\n", webSocketAccept(r.Header.Get("Sec-WebSocket-Key")))
		if err := brw.Flush(); err != nil {
			return
		}
		// Wait for the client to send something or close the connection.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		brw.ReadByte()
	}
}

func TestReverseProxyWebSocketUpgrade(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	backend := httptest.NewServer(webSocketBackend(t))
	defer backend.Close()

	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(logger.Log(proxy))
	defer front.Close()

	req, err := http.NewRequest(http.MethodGet, front.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatalf("upgrade request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d (%s), want 101; body: %s", resp.StatusCode, resp.Status, body)
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatalf("upgraded response body is %T, want io.ReadWriteCloser", resp.Body)
	}
	if _, err := rwc.Write([]byte("x")); err != nil {
		t.Fatalf("write after upgrade: %v", err)
	}
	rwc.Close()

	entry := capture.waitFor(t, "HTTP request handled", 5*time.Second)
	requireInt(t, entry, "response_code", http.StatusSwitchingProtocols)
	requireBool(t, entry, "hijacked", true)
}

func streamingBackend(release <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "response writer is not an http.Flusher", http.StatusInternalServerError)
			return
		}
		if _, err := io.WriteString(w, "first"); err != nil {
			return
		}
		flusher.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		io.WriteString(w, "second")
	}
}

func runStreamingTest(t *testing.T, wantProtoMajor int, newFront func(http.Handler) *httptest.Server) {
	t.Helper()
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	release := make(chan struct{})
	backend := httptest.NewServer(streamingBackend(release))
	defer backend.Close()

	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1

	front := newFront(logger.Log(proxy))
	defer front.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != wantProtoMajor {
		t.Fatalf("response protocol = %q, want HTTP/%d", resp.Proto, wantProtoMajor)
	}

	first := make([]byte, len("first"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first chunk was not flushed by the proxy: %v", err)
	}
	if string(first) != "first" {
		t.Fatalf("first chunk = %q, want %q", first, "first")
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading rest: %v", err)
	}
	if string(rest) != "second" {
		t.Fatalf("rest of body = %q, want %q", rest, "second")
	}
}

func TestReverseProxyStreamingHTTP1(t *testing.T) {
	runStreamingTest(t, 1, func(handler http.Handler) *httptest.Server {
		return httptest.NewServer(handler)
	})
}

func TestReverseProxyStreamingHTTP2(t *testing.T) {
	runStreamingTest(t, 2, func(handler http.Handler) *httptest.Server {
		server := httptest.NewUnstartedServer(handler)
		server.EnableHTTP2 = true
		server.StartTLS()
		return server
	})
}

func TestResponseControllerFlushAndHijack(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	mux := http.NewServeMux()
	mux.HandleFunc("/flush", func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
			return
		}
		io.WriteString(w, "flushed")
	})
	mux.HandleFunc("/hijack", func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("ResponseController.Hijack: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		io.WriteString(brw, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nhello")
		brw.Flush()
	})

	server := httptest.NewServer(logger.Log(mux))
	defer server.Close()

	resp, err := server.Client().Get(server.URL + "/flush")
	if err != nil {
		t.Fatalf("flush request: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("reading flush body: %v", err)
	}
	if string(body) != "flushed" {
		t.Fatalf("flush body = %q, want %q", body, "flushed")
	}

	resp, err = server.Client().Get(server.URL + "/hijack")
	if err != nil {
		t.Fatalf("hijack request: %v", err)
	}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("reading hijack body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "hello" {
		t.Fatalf("hijack response = %d %q, want 200 %q", resp.StatusCode, body, "hello")
	}
}

func TestAbortHandlerLogsAndPropagates(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	})

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()

	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
	}
	entries := capture.find("HTTP request handled")
	if len(entries) != 1 {
		t.Fatalf("got %d handled log entries, want 1: %v", len(entries), entries)
	}
	requireInt(t, entries[0], "response_code", http.StatusOK)
	requireBool(t, entries[0], "aborted", true)
}

func TestGoexitIsLoggedAsAborted(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		runtime.Goexit()
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler goroutine did not exit")
	}

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireBool(t, entry, "aborted", true)
	if code, ok := entry["response_code"]; ok {
		t.Fatalf("aborted request with no response logged response_code=%v", code)
	}
}

func TestHandlerCannotLeakHeadersAddedAfterRequestLog(t *testing.T) {
	for _, singleLine := range []bool{false, true} {
		name := "two lines"
		if singleLine {
			name = "single line"
		}
		t.Run(name, func(t *testing.T) {
			logs := newDelayedHandler()
			conf := httplog.DefaultConfig()
			conf.SingleLine = singleLine
			logger := httplog.New(slog.New(logs), &conf)

			handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("Authorization", "Bearer SECRET-TOKEN")
				w.WriteHeader(http.StatusNoContent)
			})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept", "text/plain")
			handler(httptest.NewRecorder(), req)

			foundHeaders := false
			for _, record := range logs.snapshot() {
				record.Attrs(func(attr slog.Attr) bool {
					if attr.Key != "headers" {
						return true
					}
					foundHeaders = true
					headers, ok := attr.Value.Any().(http.Header)
					if !ok {
						t.Fatalf("headers attribute has type %T", attr.Value.Any())
					}
					if got := headers.Get("Authorization"); got != "" {
						t.Fatalf("handler-added Authorization leaked into the log: %q", got)
					}
					return true
				})
			}
			if !foundHeaders {
				t.Fatal("no headers attribute was logged")
			}
		})
	}
}

func TestOptionalConfig(t *testing.T) {
	t.Run("single line", func(t *testing.T) {
		capture := &logCapture{}
		conf := quietConfig()
		conf.SingleLine = true
		logger := newTestLogger(capture, slog.LevelInfo, conf)

		logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "ok")
		})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/path", nil))

		if entries := capture.find("HTTP request received"); len(entries) != 0 {
			t.Fatalf("got %d request lines, want 0", len(entries))
		}
		entries := capture.find("HTTP request handled")
		if len(entries) != 1 {
			t.Fatalf("got %d handled lines, want 1", len(entries))
		}
		if entries[0]["method"] != http.MethodGet || entries[0]["URI"] != "/path" {
			t.Fatalf("handled line is missing request attributes: %v", entries[0])
		}
	})

	t.Run("status level", func(t *testing.T) {
		capture := &logCapture{}
		conf := quietConfig()
		conf.StatusLevel = func(statusCode int) slog.Level {
			if statusCode >= 500 {
				return slog.LevelWarn
			}
			return slog.LevelInfo
		}
		logger := newTestLogger(capture, slog.LevelDebug, conf)

		logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusInternalServerError)
		})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

		entry := capture.waitFor(t, "HTTP request handled", time.Second)
		if entry["level"] != "WARN" {
			t.Fatalf("level = %v, want WARN", entry["level"])
		}
	})

	t.Run("extra attrs", func(t *testing.T) {
		capture := &logCapture{}
		conf := quietConfig()
		conf.ExtraAttrs = func(r *http.Request) []slog.Attr {
			return []slog.Attr{slog.String("tenant", r.Header.Get("X-Tenant"))}
		}
		logger := newTestLogger(capture, slog.LevelInfo, conf)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Tenant", "acme")
		logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "ok")
		})(httptest.NewRecorder(), req)

		for _, msg := range []string{"HTTP request received", "HTTP request handled"} {
			entry := capture.waitFor(t, msg, time.Second)
			if entry["tenant"] != "acme" {
				t.Fatalf("%q line missing extra attr: %v", msg, entry)
			}
		}
	})

	t.Run("response size", func(t *testing.T) {
		capture := &logCapture{}
		conf := quietConfig()
		conf.ResponseSize = true
		logger := newTestLogger(capture, slog.LevelInfo, conf)

		logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "hello")
		})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

		entry := capture.waitFor(t, "HTTP request handled", time.Second)
		requireInt(t, entry, "response_size", len("hello"))
	})

	t.Run("response size via ReadFrom", func(t *testing.T) {
		capture := &logCapture{}
		conf := quietConfig()
		conf.ResponseSize = true
		logger := newTestLogger(capture, slog.LevelInfo, conf)

		logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
			// Hide the source's WriteTo so io.Copy uses ResponseWriter.ReadFrom.
			io.Copy(w, struct{ io.Reader }{strings.NewReader("hello")})
		})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

		entry := capture.waitFor(t, "HTTP request handled", time.Second)
		requireInt(t, entry, "response_size", len("hello"))
	})
}

func TestResponseBodyCaptureIsCapped(t *testing.T) {
	capture := &logCapture{}
	conf := &httplog.Config{
		BodyMaxRead:          5,
		RequestDumpLogLevel:  slog.LevelDebug,
		ResponseDumpLogLevel: slog.LevelDebug,
	}
	logger := newTestLogger(capture, slog.LevelDebug, conf)

	recorder := httptest.NewRecorder()
	logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "1234567890")
	})(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := recorder.Body.String(); got != "1234567890" {
		t.Fatalf("client response body = %q, want the full body", got)
	}
	entries := capture.find("HTTP response")
	if len(entries) != 1 {
		t.Fatalf("got %d response body lines, want 1", len(entries))
	}
	if _, ok := entries[0]["skipped"]; !ok {
		t.Fatalf("response body line should be skipped, got %v", entries[0])
	}
	requireInt(t, entries[0], "response_size", 10)
}

func TestExplicitFlushForwardedThroughMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"direct", func(w http.ResponseWriter) http.ResponseWriter { return w }},
		{"unwrap only", func(w http.ResponseWriter) http.ResponseWriter {
			return &unwrapOnlyWriter{ResponseWriter: w}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testExplicitFlushForwarded(t, tc.wrap)
		})
	}
}

func testExplicitFlushForwarded(t *testing.T, wrap func(http.ResponseWriter) http.ResponseWriter) {
	t.Helper()
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())
	release := make(chan struct{})

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, "first"); err != nil {
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		io.WriteString(w, "second")
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(wrap(w), r)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	first := make([]byte, len("first"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first chunk was not flushed by the middleware: %v", err)
	}
	if string(first) != "first" {
		t.Fatalf("first chunk = %q, want %q", first, "first")
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading rest: %v", err)
	}
	if string(rest) != "second" {
		t.Fatalf("rest of body = %q, want %q", rest, "second")
	}
}

type unwrapOnlyWriter struct {
	http.ResponseWriter
}

func (w *unwrapOnlyWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func TestBodyReadErrorStillReachesHandler(t *testing.T) {
	for _, singleLine := range []bool{false, true} {
		name := "two lines"
		if singleLine {
			name = "single line"
		}
		t.Run(name, func(t *testing.T) {
			capture := &logCapture{}
			conf := quietConfig()
			conf.SingleLine = singleLine
			conf.ExtraAttrs = func(*http.Request) []slog.Attr {
				return []slog.Attr{slog.String("tenant", "acme")}
			}
			logger := newTestLogger(capture, slog.LevelDebug, conf)

			handlerCalled := false
			handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				_, _ = io.ReadAll(r.Body)
				io.WriteString(w, "ok")
			})

			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.Body = io.NopCloser(failingReader{})
			req.ContentLength = 10
			recorder := httptest.NewRecorder()
			handler(recorder, req)

			if !handlerCalled {
				t.Fatal("handler should run even when the request body cannot be read for logging")
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("response code = %d, want 200", recorder.Code)
			}
			entry := capture.waitFor(t, "Failed to read body", time.Second)
			requireInt(t, entry, httplog.ReqIDKeyName, 1)
			if entry["tenant"] != "acme" {
				t.Fatalf("body read error line is missing extra attributes: %v", entry)
			}
			handled := capture.waitFor(t, "HTTP request handled", time.Second)
			requireInt(t, handled, "response_code", http.StatusOK)
			if singleLine {
				if entries := capture.find("HTTP request received"); len(entries) != 0 {
					t.Fatalf("single line mode emitted %d request lines", len(entries))
				}
			}
		})
	}
}

type hijackableRecorder struct {
	*httptest.ResponseRecorder
}

func (h *hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, nil
}

type informationalRecorder struct {
	header  http.Header
	code    int
	flushed bool
}

func (r *informationalRecorder) Header() http.Header {
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *informationalRecorder) WriteHeader(statusCode int) {
	// Mimic net/http: informational responses do not finalize the status.
	if statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		return
	}
	r.code = statusCode
}

func (r *informationalRecorder) Write(data []byte) (int, error) {
	return len(data), nil
}

func (r *informationalRecorder) Flush() {
	r.flushed = true
}

func TestHijackEndLineReportsCodeWrittenBeforeHijack(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelDebug, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Errorf("ResponseController.Hijack: %v", err)
		}
	})
	recorder := &hijackableRecorder{ResponseRecorder: httptest.NewRecorder()}
	handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusSwitchingProtocols)
	requireBool(t, entry, "hijacked", true)
	if entries := capture.find("HTTP response"); len(entries) != 0 {
		t.Fatalf("hijacked request emitted %d response body lines", len(entries))
	}
}

func TestInformationalStatusDoesNotBecomeFinal(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		// The final content type is only known after the 1xx response.
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data")
	})
	recorder := &informationalRecorder{}
	handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if recorder.code != http.StatusOK {
		t.Fatalf("recorder code = %d, want 200", recorder.code)
	}
	if !recorder.flushed {
		t.Fatal("final streaming response was not auto-flushed")
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestResponseCodeDefaultsToOKOnWrite(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestResponseCodeDefaultsToOKWithoutWrite(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	logger.LogFunc(func(http.ResponseWriter, *http.Request) {})(
		httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestSingleLineWithZeroBodyMaxReadLogsOnlyEndLine(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, &httplog.Config{SingleLine: true})

	bodyRead := false
	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler read body: %v", err)
		}
		bodyRead = string(body) == "secret-request"
		io.WriteString(w, "secret-response")
	})
	handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader("secret-request")))

	if !bodyRead {
		t.Fatal("handler did not receive the request body")
	}
	entries := capture.entries()
	if len(entries) != 1 {
		t.Fatalf("got %d log lines, want exactly 1: %v", len(entries), entries)
	}
	if entries[0]["msg"] != "HTTP request handled" {
		t.Fatalf("unexpected log line: %v", entries[0])
	}
	text := capture.text()
	for _, secret := range []string{"secret-request", "secret-response", "HTTP request body", "HTTP response"} {
		if strings.Contains(text, secret) {
			t.Fatalf("log output contains %q: %s", secret, text)
		}
	}
}

func TestSecondWriteHeaderKeepsFirstCode(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.WriteHeader(http.StatusInternalServerError)
	})
	recorder := &informationalRecorder{}
	handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusNotFound)
}

func TestHijackThroughUnwrapOnlyWriter(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("ResponseController.Hijack: %v", err)
			return
		}
		defer conn.Close()
		io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\nConnection: close\r\n\r\n")
		brw.Flush()
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(&unwrapOnlyWriter{ResponseWriter: w}, r)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "test")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("upgrade request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusSwitchingProtocols)
	requireBool(t, entry, "hijacked", true)
}

func newErrorLogServer(t *testing.T, handler http.Handler) (*httptest.Server, *logCapture) {
	t.Helper()
	errorLogs := &logCapture{}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(errorLogs, "", 0)
	server.Start()
	t.Cleanup(server.Close)
	return server, errorLogs
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(data []byte) (int, error) {
	n, err := c.r.Read(data)
	c.n += int64(n)
	return n, err
}

func TestHandWrittenConfigKeepsBodyDumpsAtDebug(t *testing.T) {
	capture := &logCapture{}
	// This is a v3.0.0-style config: BodyMaxRead set, dump levels left at zero
	// (Info). Debug is disabled, so nothing should be read, captured or logged.
	logger := newTestLogger(capture, slog.LevelInfo, &httplog.Config{BodyMaxRead: 4096})

	const requestBody = "secret-request"
	counter := &countingReader{r: strings.NewReader(requestBody)}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Body = io.NopCloser(counter)
	req.ContentLength = int64(len(requestBody))

	var consumedBeforeHandler int64
	var bodyReceived string
	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		consumedBeforeHandler = counter.n
		body, _ := io.ReadAll(r.Body)
		bodyReceived = string(body)
		io.WriteString(w, "secret-response")
	})
	handler(httptest.NewRecorder(), req)

	if consumedBeforeHandler != 0 {
		t.Fatalf("middleware consumed %d request bytes before the handler", consumedBeforeHandler)
	}
	if bodyReceived != requestBody {
		t.Fatalf("handler received body %q, want %q", bodyReceived, requestBody)
	}
	text := capture.text()
	if strings.Contains(text, "secret-request") || strings.Contains(text, "secret-response") {
		t.Fatalf("body content leaked into Info logs: %s", text)
	}
	for _, msg := range []string{"HTTP request body", "HTTP response"} {
		if strings.Contains(text, msg) {
			t.Fatalf("body dump %q was emitted at Info: %s", msg, text)
		}
	}
}

func TestFlushBeforeWriteDoesNotLogSuperfluous(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush: %v", err)
			return
		}
		io.WriteString(w, "data: x\n\n")
	})
	server, errorLogs := newErrorLogServer(t, handler)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(errorLogs.text(), "superfluous") {
		t.Fatalf("server logged a superfluous WriteHeader: %s", errorLogs.text())
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestFlushThenWriteHeaderLogsSentStatus(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		http.NewResponseController(w).Flush()
		w.WriteHeader(http.StatusInternalServerError)
	})
	server, _ := newErrorLogServer(t, handler)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("client status = %d, want 200", resp.StatusCode)
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestFlushAfterInformationalLogsSentStatus(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		http.NewResponseController(w).Flush()
		w.WriteHeader(http.StatusCreated)
	})
	server, _ := newErrorLogServer(t, handler)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("client status = %d, want 200", resp.StatusCode)
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusOK)
}

func TestWriteAfterHijackDoesNotRecordFakeStatus(t *testing.T) {
	capture := &logCapture{}
	logger := newTestLogger(capture, slog.LevelInfo, quietConfig())

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		defer conn.Close()
		io.WriteString(brw, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		brw.Flush()
		// Stray calls after a hijack must not manufacture a status.
		w.WriteHeader(http.StatusTeapot)
		if _, err := w.Write([]byte("x")); !errors.Is(err, http.ErrHijacked) {
			t.Errorf("Write after Hijack = %v, want http.ErrHijacked", err)
		}
	})
	server, errorLogs := newErrorLogServer(t, handler)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if strings.Contains(errorLogs.text(), "hijacked connection") || strings.Contains(errorLogs.text(), "superfluous") {
		t.Fatalf("stray post-hijack writes reached net/http: %s", errorLogs.text())
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireBool(t, entry, "hijacked", true)
	if code, ok := entry["response_code"]; ok {
		t.Fatalf("hijacked request with no known status logged response_code=%v", code)
	}
}

func TestExtraAttrsPanicStillLogsTraceableEndLine(t *testing.T) {
	for _, singleLine := range []bool{false, true} {
		name := "two lines"
		if singleLine {
			name = "single line"
		}
		t.Run(name, func(t *testing.T) {
			capture := &logCapture{}
			conf := quietConfig()
			conf.SingleLine = singleLine
			conf.ExtraAttrs = func(*http.Request) []slog.Attr {
				panic("extra attrs failed")
			}
			logger := newTestLogger(capture, slog.LevelInfo, conf)

			handler := logger.LogFunc(func(http.ResponseWriter, *http.Request) {})
			var recovered any
			func() {
				defer func() {
					recovered = recover()
				}()
				handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/extra-attrs-panic", nil))
			}()

			if recovered == nil {
				t.Fatal("ExtraAttrs panic did not propagate")
			}
			if entries := capture.find("HTTP request received"); len(entries) != 0 {
				t.Fatalf("received line was emitted despite ExtraAttrs panic: %v", entries)
			}
			entry := capture.waitFor(t, "HTTP request handled", time.Second)
			requireBool(t, entry, "aborted", true)
			if entry["method"] != http.MethodGet || entry["URI"] != "/extra-attrs-panic" {
				t.Fatalf("end line is missing request attributes: %v", entry)
			}
		})
	}
}

func TestStatusLevelPanicDoesNotHideHandlerPanic(t *testing.T) {
	capture := &logCapture{}
	conf := quietConfig()
	conf.StatusLevel = func(int) slog.Level {
		panic("status level failed")
	}
	logger := newTestLogger(capture, slog.LevelInfo, conf)

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	})
	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()

	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireBool(t, entry, "aborted", true)
	requireBool(t, entry, "status_level_panic", true)
}

func TestExtraAttrsSeesRequestID(t *testing.T) {
	capture := &logCapture{}
	conf := quietConfig()
	var sawRequestID bool
	conf.ExtraAttrs = func(r *http.Request) []slog.Attr {
		id, ok := r.Context().Value(httplog.ReqIDKey).(uint64)
		sawRequestID = ok && id > 0
		return []slog.Attr{slog.Bool("extra_saw_req_id", sawRequestID)}
	}
	logger := newTestLogger(capture, slog.LevelInfo, conf)

	logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	entry := capture.waitFor(t, "HTTP request received", time.Second)
	if !sawRequestID {
		t.Fatal("ExtraAttrs did not see the request ID in the context")
	}
	if entry["extra_saw_req_id"] != true {
		t.Fatalf("extra attribute was not logged: %v", entry)
	}
}

type trackingReadCloser struct {
	*strings.Reader
	closed bool
}

func (t *trackingReadCloser) Close() error {
	t.closed = true
	return nil
}

func TestRestoredRequestBodyClosesOriginal(t *testing.T) {
	capture := &logCapture{}
	conf := &httplog.Config{
		BodyMaxRead:          1024,
		RequestDumpLogLevel:  slog.LevelDebug,
		ResponseDumpLogLevel: slog.LevelDebug,
	}
	logger := newTestLogger(capture, slog.LevelDebug, conf)

	tracker := &trackingReadCloser{Reader: strings.NewReader("body")}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Body = tracker
	req.ContentLength = 4

	var bodyReceived string
	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyReceived = string(body)
		if err := r.Body.Close(); err != nil {
			t.Errorf("closing restored body: %v", err)
		}
	})
	handler(httptest.NewRecorder(), req)

	if bodyReceived != "body" {
		t.Fatalf("handler received %q, want body", bodyReceived)
	}
	if !tracker.closed {
		t.Fatal("restored request body did not close the original body")
	}
}

func TestStatusLevelEndLineHasRequestAttrsWhenInfoDisabled(t *testing.T) {
	capture := &logCapture{}
	conf := quietConfig()
	conf.StatusLevel = func(code int) slog.Level {
		if code >= 500 || code == 0 {
			return slog.LevelError
		}
		return slog.LevelWarn
	}
	logger := newTestLogger(capture, slog.LevelWarn, conf)

	logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/status-error", nil))

	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireInt(t, entry, "response_code", http.StatusInternalServerError)
	if entry["method"] != http.MethodGet || entry["URI"] != "/status-error" {
		t.Fatalf("end line is missing request attributes: %v", entry)
	}
}

func TestAbortEndLineHasRequestAttrsWhenInfoDisabled(t *testing.T) {
	capture := &logCapture{}
	conf := quietConfig()
	conf.StatusLevel = func(code int) slog.Level {
		if code >= 500 || code == 0 {
			return slog.LevelError
		}
		return slog.LevelWarn
	}
	logger := newTestLogger(capture, slog.LevelWarn, conf)

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	})
	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort-error", nil))
	}()

	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
	}
	entry := capture.waitFor(t, "HTTP request handled", time.Second)
	requireBool(t, entry, "aborted", true)
	if entry["method"] != http.MethodGet || entry["URI"] != "/abort-error" {
		t.Fatalf("end line is missing request attributes: %v", entry)
	}
}

func TestResponseBodyNotLoggedWhenCaptureWasDisabledAtStart(t *testing.T) {
	capture := &logCapture{}
	var level slog.LevelVar
	level.Set(slog.LevelInfo)
	conf := quietConfig()
	logger := httplog.New(slog.New(slog.NewJSONHandler(capture, &slog.HandlerOptions{Level: &level})), conf)

	handler := logger.LogFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enable Debug after capture was already disabled for this request.
		level.Set(slog.LevelDebug)
		io.WriteString(w, "response-body")
	})
	handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	if entries := capture.find("HTTP response"); len(entries) != 0 {
		t.Fatalf("response dump was emitted despite capture being disabled: %v", entries)
	}
}
