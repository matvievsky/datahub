package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

func TestRouterUsesPeerAddress(t *testing.T) {
	const peer = "192.0.2.1:8080"
	router := (&Server{}).Router().(chi.Router)
	router.Get("/peer", func(w http.ResponseWriter, r *http.Request) {
		if got := middleware.GetClientIP(r.Context()); got != "192.0.2.1" {
			t.Errorf("client IP = %q, want peer IP", got)
		}
		if r.RemoteAddr != peer {
			t.Errorf("RemoteAddr = %q, want %q", r.RemoteAddr, peer)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/peer", nil)
	req.RemoteAddr = peer
	for _, header := range []string{"X-Forwarded-For", "X-Real-IP", "True-Client-IP"} {
		req.Header.Set(header, "198.51.100.2")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
}
