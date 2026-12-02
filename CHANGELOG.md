# Changelog

## v3.1.0 - 2026-12-02

### Fixed

- `catcherflusher.ResponseWriter` can now be used in front of
  `httputil.ReverseProxy` for protocol upgrades: it implements `http.Hijacker`,
  `FlushError` and `Unwrap() http.ResponseWriter`, delegates through
  `http.ResponseController`, and records successful hijacks. Hijacked requests
  are marked with `hijacked=true`, upgrades are reported as `101`, and stray
  writes after a hijack return `http.ErrHijacked` without fabricating a status.
- Explicit flushes are always forwarded, including for non-streaming content
  types and after a 1xx response. `StreamingContentTypes` only controls the
  automatic flush after `Write`. A successful flush before any status records
  the implicit `200` committed by net/http, so the SSE
  `Content-Type` → `Flush` → `Write` pattern no longer produces a superfluous
  `WriteHeader` warning and the logged status matches the wire. A failed flush
  has no response side effects.
- The `HTTP request handled` line is emitted even when the handler panics or
  calls `runtime.Goexit()`, marked `aborted=true`; panics propagate unchanged.
- A failure to read the request body for dumping no longer rejects the request
  with a 500. It is logged as a warning with the request logger, the body is
  restored (keeping its original `Close`), and the wrapped handler still runs.
- Bodies are only read and captured when the dump will actually be emitted:
  `BodyMaxRead` must be positive and both the configured gate level and
  `slog.LevelDebug` must be enabled. This avoids consuming request bodies and
  sending `100 Continue` when nothing would be logged.
- Response capture reflects the bytes actually accepted by the underlying
  `Write`, so a failed or short write cannot log a body the client never
  received.
- A handler that writes nothing is logged as `response_code=200`.
- Only the first final `WriteHeader` status is recorded. Later calls are still
  forwarded to the underlying writer (so net/http can report them) but do not
  change the logged status.
- Header sanitisation is case-insensitive, and request headers are snapshotted
  before the handler runs so later mutations cannot leak into SingleLine logs or
  asynchronous slog handlers.
- `New` copies the caller's `Config` and clones `SanitizeHeaders` instead of
  mutating the caller or aliasing package defaults.
- `GetReqIDSLogAttr` returns an empty attribute instead of panicking when the
  context has no request ID.
- `ReadFrom` delegates to the underlying `io.ReaderFrom` when capture and
  auto-flush are disabled, preserving sendfile/`http.ServeFile` performance.
- Streaming content-type matching is case-insensitive.
- A panicking `StatusLevel` callback falls back to `Info`, records
  `status_level_panic=true`, and cannot replace a handler panic that is already
  unwinding. A panicking `ExtraAttrs` still produces a traceable end line.
- Response body capture is capped at `Config.BodyMaxRead`.

### Added

- `response_size` on the handled line when `Config.ResponseSize` is enabled.
- `Config.SingleLine` to log one end line per request instead of two.
- `Config.StatusLevel` to choose the handled line's level from the status code.
- `Config.ExtraAttrs` to attach per-request attributes to every log line. It runs
  with the request ID already present in the request context.
- `DefaultConfig()` returning the defaults with an independent
  `SanitizeHeaders` slice.
- `NewResponseWriterWithLimit` for a capped response-body capture while keeping
  the original `NewResponseWriter` signature.
- `ResponseWriter.GetResponseSize`, `GetBodyTruncated`, `IsHijacked` and
  `FlushError`.
- GitHub Actions CI for Go 1.21 and stable, plus a current `staticcheck` job.

### Behavior changes

- `BodyMaxRead: 0` now disables body handling entirely: no request-body read,
  no response capture, and no body log lines. Previously the response body was
  still captured and a "skipped" debug line could be emitted.
- Request-body dump failures no longer change the HTTP response; the handler now
  decides what to do with the body/error.
- `New(nil, ...)` falls back to `slog.Default()` instead of returning a nil
  `*Logger`.
- Body dumping now also requires `slog.LevelDebug` to be enabled, in addition
  to the configured gate level. Previously, with an Info logger and the gate at
  Info, bodies were read and captured but the Debug record was dropped. Because
  enabling Debug normally enables every higher level too, only a gate below
  Debug can block a dump; a gate at Debug or above never turns dumping off. Use
  `BodyMaxRead: 0` to disable body handling.
- `response_size` counts bytes accepted by `Write`, not necessarily bytes on the
  wire. net/http discards HEAD response bodies, so a HEAD request can still
  report a body/size.
- `catcherflusher.ResponseWriter` always satisfies `http.Hijacker`,
  `http.Flusher` and `io.ReaderFrom`, even when the underlying writer does not.
  Type assertions therefore succeed; `Hijack`/`FlushError` return an error
  wrapping `http.ErrNotSupported`, and `ReadFrom` falls back to `Write`.
- `DefaultSanitizeHeaders` now also redacts `Proxy-Authorization` and `Cookie`.
  Other headers and URI query strings are still logged as-is unless configured.

### Notes

- `FlushError` records a provisional `200` after a successful flush, matching
  net/http's writer. An intermediate writer whose `Flush` succeeds without
  actually committing headers can make that logged status differ from the final
  wire status.
- `Authorization`, `Proxy-Authorization` and `Cookie` are redacted by default.
  Other headers and URI query parameters are logged as-is unless added to
  `SanitizeHeaders` or redacted by the application. Request and response bodies
  are logged verbatim when body dumping is enabled.
- A hijacked or aborted request with no known final status omits
  `response_code`/`response_status`; `StatusLevel` receives 0 for it.
- Later `WriteHeader` calls are forwarded so net/http can report them. The
  resulting superfluous-`WriteHeader` warning may name
  `catcherflusher.ResponseWriter` rather than the handler's frame.
- `NewResponseWriter` keeps its two-argument signature. Use
  `NewResponseWriterWithLimit` for the body cap.
