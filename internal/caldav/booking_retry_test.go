package caldav

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCalDAVRetryVerifiesExistingResource(t *testing.T) {
	c := newTestClient(t)
	seedUser(t, c.db, "u1")
	p := bookingParams()
	p.BookingID = "booking-one"
	var stored, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path != "" && r.URL.Path != path {
			t.Errorf("resource URL changed %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("unconditional write")
			}
			if stored != "" {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			path = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			stored = string(raw)
			w.WriteHeader(http.StatusBadGateway)
		case http.MethodGet:
			_, _ = w.Write([]byte(stored))
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	if err := c.saveConnection(t.Context(), "u1", "host@icloud.com", "fake", srv.URL+"/dav/", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.CreateEvent(t.Context(), "u1", p); err == nil {
		t.Fatal("expected uncertain first result")
	}
	id, _, _, err := c.CreateEvent(t.Context(), "u1", p)
	if err != nil || id != srv.URL+path {
		t.Fatalf("id=%q err=%v", id, err)
	}
	stored = strings.Replace(stored, "UID:", "UID:foreign-", 1)
	if _, _, _, err := c.CreateEvent(t.Context(), "u1", p); err == nil {
		t.Fatal("adopted mismatched calendar event")
	}
}
