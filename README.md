# HTTP Log

[![Go Reference](https://pkg.go.dev/badge/github.com/hekmon/httplog/v3.svg)](https://pkg.go.dev/github.com/hekmon/httplog/v3)

HTTP Log provides a HTTP middleware that use the provided [structured logger](https://go.dev/blog/slog) to log HTTP requests and response within a Go HTTP server.
While many web frameworks already provide this, this lightweight package is useful for those who want to stick to a KISS codebase and the standard library as muxer/server.

The middleware will:

- Pre
  - Generate a unique request ID used by all log calls within the middleware
  - Logs basic info about the incoming request (host, method, URI, client IP & headers).
  - If body dumping is enabled (`Debug` must be enabled, and the configured gate must pass) it will also dump and log the body up to a certain size while still making the body available through the original request. Bodies with an unknown `Content-Length` (chunked or many HTTP/2 requests) are not dumped. Reading the body for dumping can trigger an automatic `100 Continue` for `Expect: 100-continue` requests; set `BodyMaxRead` to 0 to disable request-body reading entirely. Because small bodies are read in full before the handler runs, a client that sends part of the body and waits for a response first can stall until a timeout.
  - Prepare a response catcher (available as a separate package if you want to use only this part)
    - This custom catcher also automatically flushes data after each write if the content type is a streaming type, see the [catcherflusher](https://pkg.go.dev/github.com/hekmon/httplog/v3/catcherflusher) sub package for more information.
    - It forwards explicit `Flush` calls, exposes `Hijack`, `FlushError` and `Unwrap` (so it works in front of `httputil.ReverseProxy`, including WebSocket upgrades), and records when a connection has been hijacked.
  - Pass the unique request ID within the request context
- Call the next middleware
- Post
  - Log the status code (and status) and duration of the request.
  - If body dumping is enabled (`Debug` must be enabled, and the configured gate must pass) it will also dump and log the response body up to a certain size.
  - The end line is emitted even when the handler panics (for example `httputil.ReverseProxy` panicking with `http.ErrAbortHandler`); the panic is then re-propagated and the line is marked with `aborted=true`.

## Install

```bash
go get github.com/hekmon/httplog/v3
```

## Example

```go
package main

import (
    "fmt"
    "log/slog"
    "net/http"
    "os"

    "github.com/hekmon/httplog/v3"
)

var (
    // Global logger
    logger *slog.Logger
)

func main() {
    // Initiate a structured main logger.
    logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
        Level: slog.LevelDebug,
    }))

    // Create the httplog middleware
    httplogger := httplog.New(logger, nil)

    // Setup mux and server
    http.HandleFunc("/", httplogger.LogFunc(ActualHandlerFunc))

    // Start the server
    if err := http.ListenAndServe(":80", nil); err != nil {
        panic(err)
    }
}

func ActualHandlerFunc(w http.ResponseWriter, r *http.Request) {
    // Setup a local logger that will always print out the request ID
    logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))

    /*
        do stuff
    */

    // Let's use our local logger
    logger.Debug("this message will have the request id automatically attached to it")

    fmt.Fprintf(w, "Hello request %v!\n", r.Context().Value(httplog.ReqIDKey))
}
```

## Configuration

`New(logger, nil)` uses the defaults. Pass a `*httplog.Config` to customize the
middleware. `New` copies the config; it does not modify the struct you pass.
`New(nil, ...)` falls back to `slog.Default()`.

The safest way to change one option is to start from `DefaultConfig`:

```go
conf := httplog.DefaultConfig()
conf.SingleLine = true
httplogger := httplog.New(logger, &conf)
```

With a hand-written non-nil `Config`, zero-valued dump levels keep their `slog`
meaning (`0` is `slog.LevelInfo`). A body dump happens only when **both** the
configured gate level and `Debug` are enabled, and the dump record is emitted at
`Debug`. If `Debug` is disabled, request bodies are not read and response bodies
are not captured. Since enabling `Debug` normally enables every higher level
too, only a gate below `Debug` can block a dump; a gate set to `Debug` or above
never turns dumping off. Use `BodyMaxRead` 0 to disable body handling entirely:
request bodies are not read, response bodies are not captured, and no body log
lines are emitted.

`Authorization`, `Proxy-Authorization` and `Cookie` are redacted by default.
Other headers and URI query parameters are logged as-is; add header names to
`SanitizeHeaders` or redact query strings in your handler if they can contain
secrets. Request and response bodies are logged verbatim when body dumping is
enabled; do not enable Debug body dumps in production when bodies may contain
secrets, or set `BodyMaxRead` to 0.

| Field | Description |
| --- | --- |
| `BodyMaxRead` | Maximum number of bytes captured from a request or response body. Negative values use the default; 0 disables body handling entirely. |
| `RequestDumpLogLevel` / `ResponseDumpLogLevel` | Gate for body dumping. A dump requires both this gate and `slog.LevelDebug`; only values below `Debug` can block it. Use `BodyMaxRead` 0 to disable dumping. |
| `SanitizeHeaders` | Header names to redact (defaults to `Authorization`, `Proxy-Authorization` and `Cookie`). Names are canonicalized, so matching is case-insensitive. |
| `SingleLine` | Emit one `HTTP request handled` line instead of both the received and handled lines. |
| `StatusLevel` | Optional function choosing the handled line's level from the status code (for example, 5xx at `slog.LevelWarn`). It can receive 0 for an aborted request with no response, or a hijacked request that is not recognized as an upgrade. |
| `ExtraAttrs` | Optional function returning extra `slog.Attr`s to attach to every line for a request. It runs before the wrapped handler; the request context contains the request ID. |
| `ResponseSize` | Add a `response_size` attribute (bytes written) to the handled line. |

The middleware is also suitable in front of `httputil.ReverseProxy`, including
WebSocket upgrades and streamed responses:

```go
proxy := httputil.NewSingleHostReverseProxy(target)
proxy.FlushInterval = -1 // flush every write to the client
server.Handler = httplogger.Log(proxy)
```

## Output

#### Client

```raw
$ curl http://127.0.0.1
Hello request 1!
$ curl http://127.0.0.1
Hello request 2!
$
```

#### Server

```raw
time=2024-06-04T11:14:56.524+02:00 level=INFO msg="HTTP request received" request_id=1 host=127.0.0.1 method=GET URI=/ client=127.0.0.1:64983 headers="map[Accept:[*/*] User-Agent:[curl/8.6.0]]"
time=2024-06-04T11:14:56.525+02:00 level=DEBUG msg="this message will have the request id automatically attached to it" request_id=1
time=2024-06-04T11:14:56.525+02:00 level=INFO msg="HTTP request handled" request_id=1 response_code=200 response_status=OK response_time=452.417µs
time=2024-06-04T11:14:56.525+02:00 level=DEBUG msg="HTTP response" request_id=1 response_body="Hello request 1!\n" response_size=17
time=2024-06-04T11:14:58.761+02:00 level=INFO msg="HTTP request received" request_id=2 host=127.0.0.1 method=GET URI=/ client=127.0.0.1:64984 headers="map[Accept:[*/*] User-Agent:[curl/8.6.0]]"
time=2024-06-04T11:14:58.761+02:00 level=DEBUG msg="this message will have the request id automatically attached to it" request_id=2
time=2024-06-04T11:14:58.761+02:00 level=INFO msg="HTTP request handled" request_id=2 response_code=200 response_status=OK response_time=103.541µs
time=2024-06-04T11:14:58.761+02:00 level=DEBUG msg="HTTP response" request_id=2 response_body="Hello request 2!\n" response_size=17
```

With `Config.ResponseSize`, the handled line also includes `response_size`.
Hijacked connections add `hijacked=true` (and report the status, e.g. 101 for an
upgrade). A handler panic that passes through the middleware adds
`aborted=true`.

`response_size` counts bytes accepted by `Write`, not necessarily bytes that
reached the wire. In particular, net/http discards the body of a `HEAD`
response, so a debug body/size may still be reported for it.
