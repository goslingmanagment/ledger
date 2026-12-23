package server

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestHandlerTimesRequestsWithoutLoggingSecrets(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{Log: slog.New(slog.NewJSONHandler(&logs, nil)), Mux: http.NewServeMux()}
	s.Mux.HandleFunc("GET /v1/payouts/{person}", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusTeapot, map[string]any{"ok": true})
	})
	s.Mux.HandleFunc("GET /plain", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") })
	s.Mux.HandleFunc("GET /empty", func(http.ResponseWriter, *http.Request) {})
	h := s.Handler()
	timing := regexp.MustCompile(`^total;dur=\d+(\.\d+)?$`)
	for _, c := range []struct {
		path, route string
		status      string
	}{
		{"/v1/payouts/demo-person?token=query-secret", "GET /v1/payouts/{person}", "418"},
		{"/plain", "GET /plain", "200"},
		{"/empty", "GET /empty", "200"},
		{"/path-secret", "unmatched", "404"},
	} {
		logs.Reset()
		req := httptest.NewRequest("GET", c.path, nil)
		req.Header.Set("Authorization", "Bearer header-secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Result().Header.Get("Server-Timing"); !timing.MatchString(got) {
			t.Errorf("%s: Server-Timing %q", c.path, got)
		}
		line := logs.String()
		if !strings.Contains(line, `"route":"`+c.route+`"`) || !strings.Contains(line, `"status":`+c.status) || !strings.Contains(line, `"ms":`) {
			t.Errorf("%s: log %s", c.path, line)
		}
		if strings.Contains(line, "secret") || strings.Contains(line, "demo-person") {
			t.Errorf("%s: log leaks the request: %s", c.path, line)
		}
	}
}
