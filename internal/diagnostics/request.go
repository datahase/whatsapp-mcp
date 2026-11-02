// Package diagnostics logs request metadata only. Bodies, arguments, bearer
// tokens, callback destinations and error strings never enter these records.
package diagnostics

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"
	"time"
)

var Log = slog.New(slog.NewJSONHandler(os.Stderr, nil))

type requestKey struct{}

func ID(ctx context.Context) string { v, _ := ctx.Value(requestKey{}).(string); return v }

type writer struct {
	http.ResponseWriter
	status int
}

func (w *writer) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *writer) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(b)
}
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *writer) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		id := hex.EncodeToString(b)
		ctx := context.WithValue(r.Context(), requestKey{}, id)
		w.Header().Set("X-Request-Id", id)
		start := time.Now()
		ww := &writer{ResponseWriter: w}
		route := "other"
		switch r.URL.Path {
		case "/mcp":
			route = "mcp"
		case "/api/status":
			route = "status"
		case "/healthz":
			route = "liveness"
		}
		defer func() {
			if recover() != nil {
				if ww.status == 0 {
					http.Error(ww, "Request failed; use X-Request-Id for diagnosis. For uncertain sends check get_send_status with the original idempotency key.", 500)
				}
				Log.Error("http_panic", "request_id", id, "route", route)
			}
			status := ww.status
			if status == 0 {
				status = 200
			}
			Log.Info("http_request", "request_id", id, "route", route, "status", status, "duration_ms", time.Since(start).Milliseconds(), "cancelled", ctx.Err() != nil)
		}()
		next.ServeHTTP(ww, r.WithContext(ctx))
	})
}
