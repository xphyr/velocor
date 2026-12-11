package server

import (
	"log/slog"
	"net/http"
)

// requestWriter is what every request is answered through: it notes the status, and writeError
// notes why the request failed, so that a server error (5xx) is logged with its cause. Clients
// get the message too, but a request that isn't audited (a read) would otherwise leave no trace,
// and the audit log keeps only the start of the message.
type requestWriter struct {
	http.ResponseWriter
	status int
	err    error
}

func (w *requestWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *requestWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *requestWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *requestWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// noteError tells the requestWriter under w (through any writers wrapped around it) why the
// request failed.
func noteError(w http.ResponseWriter, err error) {
	for {
		switch x := w.(type) {
		case *requestWriter:
			x.err = err
			return
		case interface{ Unwrap() http.ResponseWriter }:
			w = x.Unwrap()
		default:
			return
		}
	}
}

// logServerError logs a request answered with a server error.
func (s *Server) logServerError(w *requestWriter, r *http.Request) {
	if w.status < 500 {
		return
	}
	attrs := []any{"method", r.Method, "path", r.URL.Path, "status", w.status}
	if w.err != nil {
		attrs = append(attrs, "err", w.err)
	}
	s.logger.Log(r.Context(), slog.LevelError, "request failed", attrs...)
}
