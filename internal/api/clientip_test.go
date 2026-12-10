package api

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.2:5000"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if got := (&Server{}).clientIP(r); got != "172.18.0.2" {
		t.Fatalf("tanpa proxy: %s", got)
	}
	// Entri pertama bisa dipalsukan; yang dipakai adalah entri dari proxy.
	if got := (&Server{cfg: Config{TrustProxy: true}}).clientIP(r); got != "203.0.113.9" {
		t.Fatalf("di belakang proxy: %s", got)
	}
}
