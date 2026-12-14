package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dmsx/internal/app"
)

func TestStalePlansEndpointReturnsAList(t *testing.T) {
	application, err := app.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	handler := New(application)
	cookie := signIn(t, handler)

	request := httptest.NewRequest(http.MethodGet, "/api/backups/stale", nil)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "[") {
		t.Fatalf("stale endpoint %d %s", response.Code, response.Body)
	}
}
