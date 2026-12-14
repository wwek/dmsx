package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dmsx/internal/app"
)

func postFrom(t *testing.T, handler http.Handler, path, body, remote string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	request.RemoteAddr = remote
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestSetupIsRefusedFromOutsideLoopback(t *testing.T) {
	application, err := app.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	handler := New(application)

	remote := postFrom(t, handler, "/api/setup", `{"password":"first-password"}`, "203.0.113.9:40000")
	if remote.Code != http.StatusForbidden {
		t.Fatalf("remote setup %d %s", remote.Code, remote.Body)
	}
	proxied := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"password":"first-password"}`))
	proxied.RemoteAddr = "127.0.0.1:40000"
	proxied.Header.Set("X-Forwarded-For", "203.0.113.9")
	proxyRec := httptest.NewRecorder()
	handler.ServeHTTP(proxyRec, proxied)
	if proxyRec.Code != http.StatusForbidden {
		t.Fatalf("proxied setup %d %s", proxyRec.Code, proxyRec.Body)
	}
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/session", nil))
	if !strings.Contains(status.Body.String(), `"configured":false`) {
		t.Fatalf("refused setup changed configuration: %s", status.Body)
	}

	local := postFrom(t, handler, "/api/setup", `{"password":"first-password"}`, "127.0.0.1:40000")
	if local.Code != http.StatusOK {
		t.Fatalf("local setup %d %s", local.Code, local.Body)
	}
}

func TestWrongPasswordIsRateLimitedPerSource(t *testing.T) {
	application, err := app.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	handler := New(application)
	if rec := postFrom(t, handler, "/api/setup", `{"password":"correct-password"}`, "127.0.0.1:40000"); rec.Code != http.StatusOK {
		t.Fatalf("setup %d %s", rec.Code, rec.Body)
	}

	const attacker = "198.51.100.7:50000"
	for i := 0; i < loginFailureLimit; i++ {
		rec := postFrom(t, handler, "/api/session", `{"password":"wrong-password"}`, attacker)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d %s", i+1, rec.Code, rec.Body)
		}
	}
	eleventh := postFrom(t, handler, "/api/session", `{"password":"correct-password"}`, attacker)
	if eleventh.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 11: got %d %s", eleventh.Code, eleventh.Body)
	}
	if eleventh.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited response has no Retry-After")
	}

	// Another source is still allowed to sign in with the right password.
	other := postFrom(t, handler, "/api/session", `{"password":"correct-password"}`, "198.51.100.8:50000")
	if other.Code != http.StatusOK {
		t.Fatalf("other source %d %s", other.Code, other.Body)
	}
}
