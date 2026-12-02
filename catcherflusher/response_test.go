package catcherflusher_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/hekmon/httplog/v3/catcherflusher"
)

type fakeWriter struct {
	header   http.Header
	code     int
	body     bytes.Buffer
	flushes  int
	hijacked bool
}

type readerFromWriter struct {
	fakeWriter
	readFromCalled bool
}

type failingWriteWriter struct {
	fakeWriter
	n   int
	err error
}

type statusRecordingWriter struct {
	fakeWriter
	codes []int
}

func (w *statusRecordingWriter) WriteHeader(statusCode int) {
	w.codes = append(w.codes, statusCode)
	w.fakeWriter.WriteHeader(statusCode)
}

type clearingHeaderWriter struct {
	fakeWriter
}

func (w *clearingHeaderWriter) WriteHeader(statusCode int) {
	w.header = make(http.Header)
	w.fakeWriter.WriteHeader(statusCode)
}

func (w *failingWriteWriter) Write(data []byte) (int, error) {
	return w.n, w.err
}

func (w *readerFromWriter) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalled = true
	return io.Copy(&w.body, r)
}

func (f *fakeWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *fakeWriter) WriteHeader(statusCode int) {
	f.code = statusCode
}

func (f *fakeWriter) Write(data []byte) (int, error) {
	return f.body.Write(data)
}

func (f *fakeWriter) Flush() {
	if f.code == 0 {
		f.code = http.StatusOK
	}
	f.flushes++
}

func (f *fakeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, nil
}

type plainWriter struct {
	header http.Header
	code   int
}

func (p *plainWriter) Header() http.Header {
	if p.header == nil {
		p.header = make(http.Header)
	}
	return p.header
}

func (p *plainWriter) Write(data []byte) (int, error) {
	return len(data), nil
}

func (p *plainWriter) WriteHeader(statusCode int) {
	p.code = statusCode
}

type unwrapOnlyWriter struct {
	http.ResponseWriter
}

func (w *unwrapOnlyWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func TestFlushIsAlwaysForwarded(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)

	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.WriteHeader(http.StatusOK)
	before := wrapped.flushes
	rw.Flush()
	if wrapped.flushes != before+1 {
		t.Fatalf("explicit Flush was not forwarded for a non-streaming content type")
	}
}

func TestFlushThroughUnwrapOnlyWriter(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(&unwrapOnlyWriter{ResponseWriter: wrapped}, false)

	if err := rw.FlushError(); err != nil {
		t.Fatalf("FlushError through Unwrap: %v", err)
	}
	if wrapped.flushes != 1 {
		t.Fatalf("underlying Flush calls = %d, want 1", wrapped.flushes)
	}
	if err := http.NewResponseController(rw).Flush(); err != nil {
		t.Fatalf("ResponseController.Flush through Unwrap: %v", err)
	}
	if wrapped.flushes != 2 {
		t.Fatalf("underlying Flush calls = %d, want 2", wrapped.flushes)
	}
}

func TestFlushNotSupported(t *testing.T) {
	rw := catcherflusher.NewResponseWriter(&plainWriter{}, false)
	if err := rw.FlushError(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("FlushError = %v, want http.ErrNotSupported", err)
	}
	if err := http.NewResponseController(rw).Flush(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("ResponseController.Flush = %v, want http.ErrNotSupported", err)
	}
}

func TestFlushFailureDoesNotCommitStatus(t *testing.T) {
	wrapped := &plainWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)

	if err := http.NewResponseController(rw).Flush(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("Flush = %v, want http.ErrNotSupported", err)
	}
	if code := rw.GetResponseCode(); code != 0 {
		t.Fatalf("failed flush recorded code %d", code)
	}
	if wrapped.code != 0 {
		t.Fatalf("failed flush committed underlying code %d", wrapped.code)
	}

	rw.WriteHeader(http.StatusNotFound)
	if code := rw.GetResponseCode(); code != http.StatusNotFound {
		t.Fatalf("recorded code = %d, want 404", code)
	}
	if wrapped.code != http.StatusNotFound {
		t.Fatalf("underlying code = %d, want 404", wrapped.code)
	}
}

func TestFlushBeforeWriteHeaderCommitsOK(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	if err := rw.FlushError(); err != nil {
		t.Fatalf("FlushError: %v", err)
	}
	if code := rw.GetResponseCode(); code != http.StatusOK {
		t.Fatalf("recorded code = %d, want 200", code)
	}
	if wrapped.code != http.StatusOK {
		t.Fatalf("underlying code = %d, want 200", wrapped.code)
	}
	if wrapped.flushes != 1 {
		t.Fatalf("underlying Flush calls = %d, want 1", wrapped.flushes)
	}
}

func TestFlushThenWriteHeaderKeepsImplicitOK(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	rw.Flush()
	rw.WriteHeader(http.StatusInternalServerError)
	if code := rw.GetResponseCode(); code != http.StatusOK {
		t.Fatalf("recorded code = %d, want 200", code)
	}
	if wrapped.code != http.StatusInternalServerError {
		t.Fatalf("underlying code = %d, want the later call to be forwarded", wrapped.code)
	}
}

func TestWriteAfterHijack(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	if _, _, err := rw.Hijack(); err != nil {
		t.Fatalf("Hijack: %v", err)
	}

	rw.WriteHeader(http.StatusOK)
	if code := rw.GetResponseCode(); code != 0 {
		t.Fatalf("WriteHeader after hijack recorded code %d", code)
	}
	if n, err := rw.Write([]byte("data")); n != 0 || !errors.Is(err, http.ErrHijacked) {
		t.Fatalf("Write after hijack = (%d, %v), want (0, http.ErrHijacked)", n, err)
	}
	if n, err := rw.ReadFrom(strings.NewReader("data")); n != 0 || !errors.Is(err, http.ErrHijacked) {
		t.Fatalf("ReadFrom after hijack = (%d, %v), want (0, http.ErrHijacked)", n, err)
	}
	if err := rw.FlushError(); !errors.Is(err, http.ErrHijacked) {
		t.Fatalf("FlushError after hijack = %v, want http.ErrHijacked", err)
	}
	if wrapped.code != 0 {
		t.Fatalf("underlying code = %d, want no write after hijack", wrapped.code)
	}
}

func TestStreamingContentTypeIsCaseInsensitive(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	rw.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
	rw.WriteHeader(http.StatusOK)
	if wrapped.flushes == 0 {
		t.Fatal("streaming content type was not detected case-insensitively")
	}
}

func TestSecondWriteHeaderKeepsFirstCode(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	rw.WriteHeader(http.StatusNotFound)
	rw.WriteHeader(http.StatusInternalServerError)
	if code := rw.GetResponseCode(); code != http.StatusNotFound {
		t.Fatalf("logged code = %d, want 404", code)
	}
	if wrapped.code != http.StatusInternalServerError {
		t.Fatalf("underlying code = %d, want the second call to be forwarded", wrapped.code)
	}
}

func TestStreamingContentTypeReadBeforeForwarding(t *testing.T) {
	wrapped := &clearingHeaderWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	rw.Header().Set("Content-Type", "text/event-stream")
	rw.WriteHeader(http.StatusOK)
	if wrapped.flushes == 0 {
		t.Fatal("streaming content type was lost when the wrapped writer replaced its headers")
	}
}

func TestLaterInformationalWriteHeaderIsForwarded(t *testing.T) {
	wrapped := &statusRecordingWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	rw.WriteHeader(http.StatusOK)
	rw.WriteHeader(http.StatusEarlyHints)
	rw.WriteHeader(http.StatusNotFound)

	want := []int{http.StatusOK, http.StatusEarlyHints, http.StatusNotFound}
	if len(wrapped.codes) != len(want) {
		t.Fatalf("underlying codes = %v, want %v", wrapped.codes, want)
	}
	for i := range want {
		if wrapped.codes[i] != want[i] {
			t.Fatalf("underlying codes = %v, want %v", wrapped.codes, want)
		}
	}
	if code := rw.GetResponseCode(); code != http.StatusOK {
		t.Fatalf("logged code = %d, want 200", code)
	}
}

func TestWriteHeaderOneHundredDoesNotFinalizeStatus(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)

	rw.WriteHeader(http.StatusEarlyHints)
	if code := rw.GetResponseCode(); code != 0 {
		t.Fatalf("informational WriteHeader set final code to %d", code)
	}

	// The final content type is only known after the 1xx response.
	rw.Header().Set("Content-Type", "text/event-stream")
	if _, err := rw.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if code := rw.GetResponseCode(); code != http.StatusOK {
		t.Fatalf("final code = %d, want 200", code)
	}
	if wrapped.code != http.StatusOK {
		t.Fatalf("underlying final code = %d, want 200", wrapped.code)
	}
	if wrapped.flushes == 0 {
		t.Fatal("streaming content type was not auto-flushed after Write")
	}
}

func TestReadFromCapturesAndCapsBody(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriterWithLimit(wrapped, true, 5)

	// Hide the source's WriteTo so io.Copy uses ResponseWriter.ReadFrom.
	src := struct{ io.Reader }{strings.NewReader("1234567890")}
	n, err := io.Copy(rw, src)
	if err != nil {
		t.Fatal(err)
	}
	if n != 10 {
		t.Fatalf("copied %d bytes, want 10", n)
	}
	if got := rw.GetResponseSize(); got != 10 {
		t.Fatalf("response size = %d, want 10", got)
	}
	if got := string(rw.GetBody()); got != "12345" {
		t.Fatalf("captured body = %q, want %q", got, "12345")
	}
	if !rw.GetBodyTruncated() {
		t.Fatal("body should be reported as truncated")
	}
}

func TestBodyCaptureIsBoundedButWriteIsNot(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriterWithLimit(wrapped, true, 5)

	if _, err := rw.Write([]byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if got := string(rw.GetBody()); got != "12345" {
		t.Fatalf("captured body = %q, want the first 5 bytes only", got)
	}
	if !rw.GetBodyTruncated() {
		t.Fatal("body should be reported as truncated")
	}
	if got := wrapped.body.String(); got != "1234567890" {
		t.Fatalf("underlying writer got %q, want the full body", got)
	}
}

func TestBodyCaptureWithoutLimit(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, true)
	if _, err := rw.Write([]byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if got := string(rw.GetBody()); got != "1234567890" {
		t.Fatalf("captured body = %q, want the full body", got)
	}
	if rw.GetBodyTruncated() {
		t.Fatal("unlimited capture should not be truncated")
	}
}

func TestCaptureOnlyWrittenBytes(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		n    int
		err  error
		want string
	}{
		{"nothing written", 0, boom, ""},
		{"partial write", 3, boom, "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := &failingWriteWriter{n: tc.n, err: tc.err}
			rw := catcherflusher.NewResponseWriter(wrapped, true)

			n, err := rw.Write([]byte("abcdef"))
			if n != tc.n || !errors.Is(err, tc.err) {
				t.Fatalf("Write = (%d, %v), want (%d, %v)", n, err, tc.n, tc.err)
			}
			if got := string(rw.GetBody()); got != tc.want {
				t.Fatalf("captured body = %q, want %q", got, tc.want)
			}
			if got := rw.GetResponseSize(); got != int64(tc.n) {
				t.Fatalf("response size = %d, want %d", got, tc.n)
			}
		})
	}
}

func TestNonStreamingWritesDoNotAutoFlush(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)

	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.WriteHeader(http.StatusOK)
	if wrapped.flushes != 0 {
		t.Fatalf("WriteHeader auto-flushed %d times for a non-streaming content type", wrapped.flushes)
	}
	if _, err := rw.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if wrapped.flushes != 0 {
		t.Fatalf("Write auto-flushed %d times for a non-streaming content type", wrapped.flushes)
	}
	rw.Flush()
	if wrapped.flushes != 1 {
		t.Fatalf("explicit Flush forwarded %d times, want 1", wrapped.flushes)
	}
}

func TestReadFromDelegatesWhenCaptureAndFlushAreOff(t *testing.T) {
	wrapped := &readerFromWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	n, err := rw.ReadFrom(strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if !wrapped.readFromCalled {
		t.Fatal("ReadFrom did not delegate to the underlying io.ReaderFrom")
	}
	if n != 5 || rw.GetResponseSize() != 5 {
		t.Fatalf("copied = %d, response size = %d, want 5", n, rw.GetResponseSize())
	}
}

func TestReadFromDoesNotDelegateWhenCapturing(t *testing.T) {
	wrapped := &readerFromWriter{}
	rw := catcherflusher.NewResponseWriterWithLimit(wrapped, true, 10)
	if _, err := rw.ReadFrom(strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if wrapped.readFromCalled {
		t.Fatal("ReadFrom delegated despite body capture being enabled")
	}
	if got := string(rw.GetBody()); got != "hello" {
		t.Fatalf("captured body = %q, want hello", got)
	}
}

func TestHijack(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(wrapped, false)
	if _, _, err := rw.Hijack(); err != nil {
		t.Fatalf("Hijack: %v", err)
	}
	if !wrapped.hijacked || !rw.IsHijacked() {
		t.Fatal("hijack was not recorded")
	}
	if rw.Unwrap() != wrapped {
		t.Fatal("Unwrap did not return the underlying writer")
	}

	notAHijacker := &plainWriter{}
	rw = catcherflusher.NewResponseWriter(notAHijacker, false)
	if _, _, err := rw.Hijack(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("Hijack error = %v, want http.ErrNotSupported", err)
	}
	if rw.IsHijacked() {
		t.Fatal("failed hijack should not be recorded")
	}
}

func TestHijackThroughUnwrapOnlyWriter(t *testing.T) {
	wrapped := &fakeWriter{}
	rw := catcherflusher.NewResponseWriter(&unwrapOnlyWriter{ResponseWriter: wrapped}, false)
	if _, _, err := rw.Hijack(); err != nil {
		t.Fatalf("Hijack through Unwrap: %v", err)
	}
	if !wrapped.hijacked || !rw.IsHijacked() {
		t.Fatal("hijack through Unwrap was not recorded")
	}
}
