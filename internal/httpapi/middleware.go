package httpapi

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

// instrumented records metrics, optionally writes an access log and turns
// handler panics into 500 responses.
type instrumented struct {
	next      http.Handler
	logger    *slog.Logger
	metrics   *Metrics
	accessLog bool
}

// ServeHTTP times the request, recovers panics, then records metrics and logs.
func (h *instrumented) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}

	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			h.metrics.panics.Add(1)
			h.logger.LogAttrs(r.Context(), slog.LevelError, "panic serving request",
				slog.Any("panic", p),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("stack", string(debug.Stack())))
			if rec.status == 0 {
				http.Error(rec, "internal server error", http.StatusInternalServerError)
			}
		}

		d := time.Since(start)
		status := rec.statusCode()
		h.metrics.observe(r.Method, status, d)

		if h.accessLog || status >= http.StatusInternalServerError {
			level := slog.LevelInfo
			if status >= http.StatusInternalServerError {
				level = slog.LevelError
			}
			h.logger.LogAttrs(r.Context(), level, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("duration", d),
				slog.String("remote", r.RemoteAddr),
				slog.String("request_id", r.Header.Get("X-Request-Id")))
		}
	}()

	h.next.ServeHTTP(rec, r)
}

// statusRecorder captures the status code and body size written by a handler.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

// WriteHeader records the first status code and forwards it.
func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// Write records an implicit 200 and the bytes written, then forwards p.
func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// statusCode returns the recorded status, defaulting to 200 when nothing was written.
func (r *statusRecorder) statusCode() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}
