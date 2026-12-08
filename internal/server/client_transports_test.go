package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDisableClientHTTPLeavesManagementAvailable(t *testing.T) {
	app, err := New(nil, nil, Options{JWTSecret: strings.Repeat("s", 32), JWTExpiry: time.Hour, DisableClientHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	for path, code := range map[string]int{
		"/api/client/config?name=service": 404,
		"/api/client/watch":               404,
		"/api/admin/me":                   401,
		"/health/live":                    200,
	} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != code {
			t.Errorf("GET %s = %d; want %d", path, rec.Code, code)
		}
	}
}
