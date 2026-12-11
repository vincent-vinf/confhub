package settings_test

import (
	"strings"
	"testing"

	"github.com/vincent-vinf/confhub/internal/settings"
)

func TestEdgeUsesLocalLoginAndDedicatedReplicationCredentials(t *testing.T) {
	env := func(key string) string {
		switch key {
		case "CONFHUB_DSN":
			return "postgres://test/local"
		case "CONFHUB_ROLE":
			return "edge"
		case "CONFHUB_REPLICATION_URL":
			return "ws://cloud:8080/api/replication/watch"
		case "CONFHUB_REPLICATION_TOKEN":
			return "01234567890123456789012345678901"
		case "CONFHUB_JWT_SECRET":
			return "edge-only-jwt-secret-at-least-32-bytes"
		}
		return ""
	}
	s, err := settings.Parse(nil, env)
	if err != nil || s.Role != "edge" || s.ReplicationTransport != "websocket" {
		t.Fatal(s, err)
	}
	for _, args := range [][]string{{"--jwt-secret", ""}, {"--jwt-secret", "short"}, {"--role", "unknown"}, {"--replication-token", "short"}, {"--replication-url", "http://cloud"}, {"--replication-transport", "unknown"}, {"--replication-lease", "0s"}, {"--replication-transport", "nats", "--replication-url", "nats://broker:4222", "--replication-subject", "confhub.*"}} {
		if _, err := settings.Parse(args, env); err == nil {
			t.Fatal("accepted invalid edge settings", args)
		}
	}
}

func TestNATSReplicationPasswordSettings(t *testing.T) {
	for _, tc := range []struct{ name, seeds, user, password, wantError string }{
		{"seeds", "nats://broker-1, nats://[::1]:4222", "repl", "test-password", ""},
		{"missing user", "nats://broker", "", "test-password", "CONFHUB_REPLICATION_NATS_USER"},
		{"missing password", "nats://broker", "repl", "", "CONFHUB_REPLICATION_NATS_PASSWORD"},
		{"TLS", "tls://broker", "repl", "test-password", "CONFHUB_REPLICATION_URL"},
		{"userinfo", "nats://repl:test-password@broker", "repl", "test-password", "CONFHUB_REPLICATION_URL"},
		{"invalid second seed", "nats://broker,https://other", "repl", "test-password", "CONFHUB_REPLICATION_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"CONFHUB_DSN": "test", "CONFHUB_JWT_SECRET": strings.Repeat("s", 32),
				"CONFHUB_ROLE": "cloud", "CONFHUB_REPLICATION_TRANSPORT": "nats",
				"CONFHUB_REPLICATION_TOKEN": strings.Repeat("t", 32), "CONFHUB_REPLICATION_URL": tc.seeds,
				"CONFHUB_REPLICATION_NATS_USER": tc.user, "CONFHUB_REPLICATION_NATS_PASSWORD": tc.password,
			}
			s, err := settings.Parse(nil, func(key string) string { return env[key] })
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "test-password") {
					t.Fatalf("expected redacted error for %s", tc.wantError)
				}
				return
			}
			if err != nil || s.ReplicationNATSAuth.User != tc.user || s.ReplicationNATSAuth.Password != tc.password || s.ReplicationToken != env["CONFHUB_REPLICATION_TOKEN"] {
				t.Fatal("broker credentials or replication token not wired independently")
			}
		})
	}
}

func TestUserReplicationSettings(t *testing.T) {
	for _, tc := range []struct {
		name, role, transport, url, users, auth string
		allowPlaintext                          string
		args                                    []string
		wantUsers                               bool
		wantAuth, wantError                     string
	}{
		{name: "default off", role: "edge", url: "ws://cloud/watch", wantAuth: "optional"},
		{name: "standalone rejected", role: "standalone", users: "true", wantError: "requires cloud or edge"},
		{name: "malformed environment", role: "edge", users: "sometimes", wantError: "must be boolean"},
		{name: "flag overrides malformed environment", role: "edge", users: "sometimes", url: "wss://cloud/watch", args: []string{"--replication-users"}, wantUsers: true, wantAuth: "required"},
		{name: "flag disables environment", role: "edge", users: "true", url: "ws://cloud/watch", args: []string{"--replication-users=false"}, wantAuth: "optional"},
		{name: "plaintext websocket rejected", role: "edge", users: "true", url: "ws://cloud/watch", wantError: "wss://"},
		{name: "plaintext cloud websocket rejected", role: "cloud", users: "true", wantError: "requires HTTPS on the cloud listener"},
		{name: "cloud HTTPS listener", role: "cloud", users: "true", args: []string{"--https"}, wantUsers: true, wantAuth: "required"},
		{name: "explicit client auth environment", role: "edge", users: "true", url: "wss://cloud/watch", auth: "optional", wantUsers: true, wantAuth: "optional"},
		{name: "explicit client auth flag", role: "edge", users: "true", url: "wss://cloud/watch", args: []string{"--client-auth=off"}, wantUsers: true, wantAuth: "off"},
		{name: "cloud password NATS rejected for users", role: "cloud", users: "true", transport: "nats", url: "nats://broker", wantError: "replication-users"},
		{name: "edge password NATS rejected for users", role: "edge", users: "true", transport: "nats", url: "nats://broker", wantError: "replication-users"},
		{name: "cloud password NATS explicit opt-in", role: "cloud", users: "true", transport: "nats", url: "nats://broker", allowPlaintext: "true", wantUsers: true, wantAuth: "required"},
		{name: "edge password NATS explicit opt-in", role: "edge", users: "true", transport: "nats", url: "nats://broker", allowPlaintext: "true", wantUsers: true, wantAuth: "required"},
		{name: "opt-in does not relax WebSocket TLS", role: "edge", users: "true", url: "ws://cloud/watch", allowPlaintext: "true", wantError: "wss://"},
		{name: "malformed NATS user replication opt-in", role: "cloud", users: "true", transport: "nats", url: "nats://broker", allowPlaintext: "yes-please", wantError: "replication-allow-plaintext-nats-users must be boolean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"CONFHUB_DSN":                                    "postgres://test/local",
				"CONFHUB_JWT_SECRET":                             "test-jwt-secret-at-least-32-bytes-long",
				"CONFHUB_REPLICATION_TOKEN":                      "test-replication-token-at-least-32-bytes",
				"CONFHUB_ROLE":                                   tc.role,
				"CONFHUB_REPLICATION_TRANSPORT":                  tc.transport,
				"CONFHUB_REPLICATION_URL":                        tc.url,
				"CONFHUB_REPLICATION_USERS":                      tc.users,
				"CONFHUB_REPLICATION_ALLOW_PLAINTEXT_NATS_USERS": tc.allowPlaintext,
				"CONFHUB_REPLICATION_NATS_USER":                  "fixture",
				"CONFHUB_REPLICATION_NATS_PASSWORD":              "fixture-password",
				"CONFHUB_CLIENT_AUTH":                            tc.auth,
			}
			s, err := settings.Parse(tc.args, func(key string) string { return env[key] })
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("want error containing %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || s.ReplicationUsers != tc.wantUsers || s.ClientAuth != tc.wantAuth {
				t.Fatalf("replication-users=%t client-auth=%q err=%v; want %t, %q, no error", s.ReplicationUsers, s.ClientAuth, err, tc.wantUsers, tc.wantAuth)
			}
		})
	}
}

func TestReadOnlyModeIsIndependentFromCloudEdgeRoles(t *testing.T) {
	env := func(key string) string {
		return map[string]string{
			"CONFHUB_DSN":               "postgres://test/local",
			"CONFHUB_JWT_SECRET":        "test-jwt-secret-at-least-32-bytes-long",
			"CONFHUB_REPLICATION_TOKEN": "test-replication-token-at-least-32-bytes",
			"CONFHUB_REPLICATION_URL":   "ws://cloud:8080/api/replication/watch",
		}[key]
	}
	for _, role := range []string{"standalone", "cloud", "edge"} {
		t.Run(role, func(t *testing.T) {
			if _, err := settings.Parse([]string{"--role", role}, env); err != nil {
				t.Fatal(err)
			}
			s, err := settings.Parse([]string{"--role", role, "--read-only"}, env)
			if role == "standalone" {
				if err != nil || !s.ReadOnly {
					t.Fatal(s, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "read-only requires standalone") {
				t.Fatalf("accepted incompatible role %s: %v", role, err)
			}
		})
	}
}
