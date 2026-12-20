package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRavenCredentialCannotAccessNormalAdminAPI(t *testing.T) {
	h, database, key, _ := setupWorkspaceWithDB(t)
	if _, err := database.Exec("UPDATE api_keys SET raven_only=1"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		want int
	}{{"/v1/users", 403}, {"/v1/raven/status", 200}} {
		request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		h.RequireAuth(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })(response, request)
		if response.Code != test.want {
			t.Fatalf("%s status=%d", test.path, response.Code)
		}
	}
}
