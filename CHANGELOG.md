# Changelog

## v3.1.0 - 2026-12-02

### Fixed

- `catcherflusher.ResponseWriter` now implements `http.Hijacker`, `FlushError`
  and `Unwrap() http.ResponseWriter`. Flush and hijack both delegate through
  `http.ResponseController`, so writers that only expose `Unwrap` are supported.
  Hijacked requests are marked with `hijacked=true` on the end line and no
  longer log `response_code=0`; upgrades are reported as `101`.
- Explicit `Flush()` calls are always forwarded, including for content types
  outside `StreamingContentTypes` and after a 1xx `WriteHeader`.
  `StreamingContentTypes` now only controls the automatic flush performed after
  each `Write`. `FlushError` reports `http.ErrNotSupported` when no writer in the
  chain supports flushing. Flushing before any `WriteHeader`/`Write` records the
  implicit `200` that net/http sends when the flush succeeds, so the logged
  status matches the wire and the standard SSE `Content-Type` → `Flush` → `Write`
  pattern no longer produces a superfluous `WriteHeader` warning. A failed flush
  does not commit or record any status.
- Writes and `WriteHeader` calls after a successful `Hijack` are ignored:
  `Write`/`ReadFrom` return `http.ErrHijacked` and no fabricated `200` is
  recorded for the end line.
- Body dump records are emitted at `slog.LevelDebug` again, as in v3.0.0.
  `RequestDumpLogLevel`/`ResponseDumpLogLevel` only gate whether dumping is
  attempted, so a v3.0.0-style hand-written config cannot move bodies into
  Info-level logs.
- Streaming content-type matching is now case-insensitive.
- The `HTTP request handled` line is emitted from a deferred function. A handler
  panic (for example `httputil.ReverseProxy` aborting with
  `http.ErrAbortHandler`) or `runtime.Goexit()` still produces an end line,
  marked with `aborted=true`. Panics now propagate unchanged instead of being
  recovered and re-panicked.
- A failure to read the request body for dumping no longer rejects the request
  with a 500. The error is logged as a warning with the request's own logger,
  the body is restored, and the wrapped handler still runs. The end line is
  logged for this path too, including with `Config.SingleLine`.
- A handler that writes nothing is logged as `response_code=200` instead of 0.
- Only the first final `WriteHeader` status is recorded; later calls are
  ignored.
- Header sanitisation is now case-insensitive (`x-api-key` redacts
  `X-Api-Key`). Request headers are snapshotted before the wrapped handler runs,
  so headers added or modified by the handler cannot be logged unredacted in
  SingleLine mode or by asynchronous/buffering slog handlers.
- `New` no longer mutates the caller's `Config`; it copies it and clones the
  sanitized header list. `New(nil, ...)` falls back to `slog.Default()` instead
  of returning a nil logger.
- The deferred end line is registered before `ExtraAttrs` runs, and request
  attributes are snapshotted first, so a panic in a user callback still
  produces a traceable `aborted=true` line. A panicking `StatusLevel` callback
  falls back to `Info`, adds `status_level_panic=true`, and does not replace an
  existing handler panic.
- `GetReqIDSLogAttr` no longer panics when the context has no request ID; it
  returns an empty `slog.Attr`.
- `ReadFrom` delegates to the underlying `io.ReaderFrom` when body capture and
  auto-flushing are disabled, preserving sendfile/`http.ServeFile` performance.
- Hijacked requests no longer emit an empty debug response-body line.

### Added

- `response_size` on the handled line when `Config.ResponseSize` is enabled.
- `Config.SingleLine` to log one end line per request instead of two.
- `Config.StatusLevel` to choose the handled line's level from the status code.
- `Config.ExtraAttrs` to attach per-request attributes to every log line.
- `DefaultConfig()` returns the default configuration, including Debug dump
  levels and a cloned `SanitizeHeaders` slice, for safe customization.
- `NewResponseWriterWithLimit` adds the body cap without changing the original
  `NewResponseWriter` signature.
- `ResponseWriter.GetResponseSize`, `GetBodyTruncated`, `IsHijacked` and
  `FlushError`.
- Response body capture is capped at `Config.BodyMaxRead`.

### Behavior changes

- A non-nil zero-value `Config` keeps the v3.0.0 dump-level semantics: the
  levels are gates and 0 means Info. Body records are always emitted at Debug,
  so with an Info logger they are dropped; use `DefaultConfig()` if you want
  Debug gates. `BodyMaxRead` 0 disables body handling entirely: the request body
  is not read, the response body is not captured, and no body log lines are
  emitted. This keeps `&Config{SingleLine: true}` to one line with no body
  content.
- `New` no longer modifies the caller's struct or aliases the default
  `SanitizeHeaders` slice.
- Request body dump failures no longer change the HTTP response; the handler now
  decides what to do with the body/error.

### Changed

- The README now uses the v3 import path, the two-argument `New` signature and
  documents the current dump/body behaviour.
- Added tests using `net/http/httptest`, including WebSocket upgrades through
  `httputil.ReverseProxy`, streaming over HTTP/1.1 and HTTP/2, explicit flush
  forwarding through Unwrap-only writers, `http.ResponseController`
  flush/hijack, flush-before-write and 1xx status tracking, body read errors,
  double `WriteHeader`, hijack status reporting, post-hijack writes, bounded
  body capture, abort panics/`runtime.Goexit`, body-dump levels and header
  mutation after request logging.
