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
	env["CONFHUB_CLIENT_NATS_URL"] = "tls://broker:4222"
	const accounts = "group_a:12345678-1234-1234-1234-123456789abc"
	env["CONFHUB_CLIENT_NATS_ACCOUNTS"] = accounts
	secure, err := Parse(nil, read)
	if err != nil || secure.ClientHTTP || !secure.ClientNATS || secure.ClientNATSOptions.URL != "tls://broker:4222" || secure.ClientNATSOptions.Accounts != accounts || secure.ClientAuth != "required" {
		t.Fatalf("unexpected NATS-only configuration: %t/%t/%s %v", secure.ClientHTTP, secure.ClientNATS, secure.ClientAuth, err)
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
