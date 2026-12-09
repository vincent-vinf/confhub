package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReplicationWebSocketRequiresTLSWhenReplicatingUsers(t *testing.T) {
	token := strings.Repeat("r", 32)
	for _, tc := range []struct {
		name       string
		users, tls bool
		want       int
	}{
		{name: "plaintext user replication rejected", users: true, want: http.StatusForbidden},
		// Neither of these is an actual upgrade request. Getting the upgrader's
		// Bad Request response proves the request made it past the TLS guard.
		{name: "TLS user replication permitted", users: true, tls: true, want: http.StatusBadRequest},
		{name: "legacy plaintext replication permitted", want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(nil, nil, Options{JWTSecret: strings.Repeat("s", 32), JWTExpiry: time.Hour, ReplicationToken: token, ReplicationUsers: tc.users})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/replication/watch", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Forwarded-Proto", "https")
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			res := httptest.NewRecorder()
			s.Handler().ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", res.Code, tc.want, res.Body.String())
			}
		})
	}
}
