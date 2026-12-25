package handler_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProviderMissingAtCallbackCannotFallBackToGoogle(t *testing.T) {
	h, gc, _, user := newHandlerWithGCal(t)
	state, err := gc.EncryptState("microsoft\x1f" + user)
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately omit the code. Catch the provider mismatch before exchange.
	req := httptest.NewRequest(http.MethodGet, "/v1/calendar/callback?state="+url.QueryEscape(state), nil)
	rec := httptest.NewRecorder()
	h.CalendarCallback(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "original calendar provider") {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
}
