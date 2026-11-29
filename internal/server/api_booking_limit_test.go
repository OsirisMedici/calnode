package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAPIOrPublicLimitKeepsIndependentBoundedLanes(t *testing.T) {
	handled := 0
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer valid-test-key" && r.Header.Get("X-API-Key") != "valid-test-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	h := APIOrPublicLimit(auth, RateLimit(1, time.Hour), RateLimit(3, time.Hour))(func(w http.ResponseWriter, r *http.Request) {
		handled++
		w.WriteHeader(http.StatusNoContent)
	})
	request := func(header, key string) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/bookings", nil)
		r.RemoteAddr = "192.0.2.10:32100"
		if header != "" {
			r.Header.Set(header, key)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for i, input := range []struct {
		header, value string
		status        int
	}{
		{"", "", 204}, {"", "", 429},
		{"Authorization", "Bearer invalid-test-key", 401},
		{"Authorization", "Bearer valid-test-key", 204},
		{"X-API-Key", "valid-test-key", 204},
		{"Authorization", "Bearer valid-test-key", 429},
		{"Cookie", "calnode_session=irrelevant", 429},
	} {
		if got := request(input.header, input.value); got != input.status {
			t.Fatalf("request %d: got %d, want %d", i, got, input.status)
		}
	}
	if handled != 3 {
		t.Fatalf("handler ran %d times, want 3", handled)
	}
}
