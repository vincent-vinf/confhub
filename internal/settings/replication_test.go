package settings_test

import (
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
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

func TestNATSReplicationTLSSettings(t *testing.T) {
	for _, tc := range []struct {
		name, seeds, required, caFile, certFile string
		secure                                  bool
		wantError                               string
	}{
		{name: "plaintext seeds with default and explicit ports", seeds: "nats://broker-1, nats://[::1]:4222/"},
		{name: "force verified TLS", seeds: "nats://broker:4222", required: "true", secure: true},
		{name: "TLS scheme requires TLS for every seed", seeds: "nats://broker-1:4222,tls://broker-2:4222", secure: true},
		{name: "invalid TLS switch", seeds: "nats://broker:4222", required: "sometimes", wantError: "must be boolean"},
		{name: "invalid second seed", seeds: "nats://broker:4222,https://other:4222", wantError: "invalid NATS replication URL"},
		{name: "empty query", seeds: "nats://broker?", wantError: "invalid NATS replication URL"},
		{name: "empty fragment", seeds: "nats://broker#", wantError: "invalid NATS replication URL"},
		{name: "out of range port", seeds: "tls://broker:65536", wantError: "invalid NATS replication URL port"},
		{name: "zero port", seeds: "nats://broker:0", wantError: "invalid NATS replication URL port"},
		{name: "trailing slash without port", seeds: "nats://broker/", wantError: "requires an explicit port"},
		{name: "missing CA", seeds: "nats://broker:4222", caFile: t.TempDir() + "/missing.pem", wantError: "read replication TLS CA"},
		{name: "unpaired identity", seeds: "nats://broker:4222", certFile: "client.pem", wantError: "must be configured together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := func(key string) string {
				return map[string]string{
					"CONFHUB_DSN":                       "postgres://test/local",
					"CONFHUB_JWT_SECRET":                "test-jwt-secret-at-least-32-bytes-long",
					"CONFHUB_ROLE":                      "cloud",
					"CONFHUB_REPLICATION_TRANSPORT":     "nats",
					"CONFHUB_REPLICATION_TOKEN":         "test-replication-token-at-least-32-bytes",
					"CONFHUB_REPLICATION_URL":           tc.seeds,
					"CONFHUB_REPLICATION_TLS_REQUIRED":  tc.required,
					"CONFHUB_REPLICATION_TLS_CA_FILE":   tc.caFile,
					"CONFHUB_REPLICATION_TLS_CERT_FILE": tc.certFile,
				}[key]
			}
			s, err := settings.Parse(nil, env)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("want error containing %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			options := nats.GetDefaultOptions()
			for _, opt := range s.ReplicationNATSOptions {
				if err := opt(&options); err != nil {
					t.Fatal(err)
				}
			}
			if options.Secure != tc.secure || tc.secure && (options.TLSConfig == nil || options.TLSConfig.InsecureSkipVerify) {
				t.Fatalf("unexpected TLS settings: secure=%v config=%v", options.Secure, options.TLSConfig != nil)
			}
		})
	}
}

func TestUserReplicationSettings(t *testing.T) {
	for _, tc := range []struct {
		name, role, transport, url, users, tlsRequired, auth string
		args                                                 []string
		wantUsers                                            bool
		wantAuth, wantError                                  string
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
		{name: "plaintext cloud NATS rejected", role: "cloud", users: "true", transport: "nats", url: "nats://broker", wantError: "verified NATS TLS"},
		{name: "plaintext edge NATS rejected", role: "edge", users: "true", transport: "nats", url: "nats://broker", wantError: "verified NATS TLS"},
		{name: "verified NATS by option", role: "cloud", users: "true", transport: "nats", url: "nats://broker", tlsRequired: "true", wantUsers: true, wantAuth: "required"},
		{name: "verified NATS by scheme", role: "edge", users: "true", transport: "nats", url: "tls://broker", wantUsers: true, wantAuth: "required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"CONFHUB_DSN":                      "postgres://test/local",
				"CONFHUB_JWT_SECRET":               "test-jwt-secret-at-least-32-bytes-long",
				"CONFHUB_REPLICATION_TOKEN":        "test-replication-token-at-least-32-bytes",
				"CONFHUB_ROLE":                     tc.role,
				"CONFHUB_REPLICATION_TRANSPORT":    tc.transport,
				"CONFHUB_REPLICATION_URL":          tc.url,
				"CONFHUB_REPLICATION_USERS":        tc.users,
				"CONFHUB_REPLICATION_TLS_REQUIRED": tc.tlsRequired,
				"CONFHUB_CLIENT_AUTH":              tc.auth,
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
