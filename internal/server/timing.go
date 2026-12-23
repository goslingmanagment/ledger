package server

import (
	"net/http"
	"strconv"
	"time"
)

// Handler is Mux with the time of every request: Server-Timing in the answer and a line in the log. The line names the
// route's pattern, never the URL or a header: a path may name a person, a query or a header may carry a secret.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &timedWriter{ResponseWriter: w, start: time.Now()}
		finished := false
		defer func() {
			if !finished && tw.status == 0 {
				tw.status = http.StatusInternalServerError // a panic: net/http drops the connection
			}
			route := r.Pattern // set by Mux
			if route == "" {
				route = "unmatched"
			}
			s.Log.Info("request", "method", r.Method, "route", route, "status", tw.status, "ms", millis(time.Since(tw.start)))
		}()
		s.Mux.ServeHTTP(tw, r)
		if tw.status == 0 {
			tw.WriteHeader(http.StatusOK)
		}
		finished = true
	})
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// timedWriter puts Server-Timing on the answer when its header goes out: total is the time until then.
type timedWriter struct {
	http.ResponseWriter
	start  time.Time
	status int // 0 until the header is sent
}

func (w *timedWriter) WriteHeader(code int) {
	if w.status == 0 && code >= http.StatusOK { // 1xx precede the answer
		w.status = code
		w.Header().Set("Server-Timing", "total;dur="+strconv.FormatFloat(millis(time.Since(w.start)), 'f', -1, 64))
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timedWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *timedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
