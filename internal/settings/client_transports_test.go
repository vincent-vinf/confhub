package settings

import (
	"strings"
	"testing"
)

func TestClientTransportSwitches(t *testing.T) {
	env := map[string]string{"CONFHUB_DSN": "test", "CONFHUB_JWT_SECRET": strings.Repeat("s", 32)}
	read := func(k string) string { return env[k] }
	defaults, err := Parse(nil, read)
	if err != nil || !defaults.ClientHTTP || defaults.ClientNATS || defaults.ClientAuth != "required" {
		t.Fatalf("unexpected default transports: %t/%t/%s %v", defaults.ClientHTTP, defaults.ClientNATS, defaults.ClientAuth, err)
	}
	env["CONFHUB_CLIENT_HTTP"] = "false"
	env["CONFHUB_CLIENT_NATS"] = "true"
	env["CONFHUB_CLIENT_NATS_URL"] = "nats://broker:4222"
	if _, err := Parse([]string{"migrate"}, read); err != nil {
		t.Fatalf("schema migration should not require responder credentials: %v", err)
	}
	for _, key := range []string{"CONFHUB_CLIENT_NATS_USER", "CONFHUB_CLIENT_NATS_PASSWORD"} {
		if _, err := Parse(nil, read); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected missing %s", key)
		}
		env[key] = "test-" + key
	}
	configured, err := Parse(nil, read)
	if err != nil || configured.ClientHTTP || !configured.ClientNATS || configured.ClientNATSOptions.URL != env["CONFHUB_CLIENT_NATS_URL"] || configured.ClientAuth != "required" || configured.ClientNATSOptions.User != env["CONFHUB_CLIENT_NATS_USER"] || configured.ClientNATSOptions.Password != env["CONFHUB_CLIENT_NATS_PASSWORD"] {
		t.Fatal("unexpected NATS-only configuration")
	}
	if _, err := Parse([]string{"--client-nats=typo"}, read); err == nil {
		t.Fatal("accepted an invalid transport switch")
	}
	env["CONFHUB_CLIENT_AUTH"] = "sometimes"
	if _, err := Parse(nil, read); err == nil {
		t.Fatal("accepted an invalid client auth mode")
	}
	env["CONFHUB_CLIENT_AUTH"] = "required"
	if _, err := Parse([]string{"--client-auth=off"}, read); err != nil {
		t.Fatalf("explicit client auth override failed: %v", err)
	}
	for key := range env {
		if key != "CONFHUB_DSN" && key != "CONFHUB_JWT_SECRET" {
			delete(env, key)
		}
	}
	env["CONFHUB_ROLE"] = "edge"
	env["CONFHUB_REPLICATION_TOKEN"] = strings.Repeat("t", 32)
	env["CONFHUB_REPLICATION_URL"] = "ws://cloud:8080/api/replication/watch"
	edge, err := Parse(nil, read)
	if err != nil || edge.ClientAuth != "optional" {
		t.Fatalf("unexpected edge client auth default: %q %v", edge.ClientAuth, err)
	}
	env["CONFHUB_CLIENT_AUTH"] = "required"
	if required, err := Parse(nil, read); err != nil || required.ClientAuth != "required" {
		t.Fatalf("explicit edge client auth ignored: %q %v", required.ClientAuth, err)
	}
}
