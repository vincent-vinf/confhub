package settings

import (
	"strings"
	"testing"
)

func TestClientTransportSwitches(t *testing.T) {
	env := map[string]string{"CONFHUB_DSN": "test", "CONFHUB_JWT_SECRET": strings.Repeat("s", 32)}
	read := func(k string) string { return env[k] }
	defaults, err := Parse(nil, read)
	if err != nil || !defaults.ClientHTTP || defaults.ClientNATS {
		t.Fatalf("unexpected default transports: %t/%t %v", defaults.ClientHTTP, defaults.ClientNATS, err)
	}
	env["CONFHUB_CLIENT_HTTP"] = "false"
	env["CONFHUB_CLIENT_NATS"] = "true"
	env["CONFHUB_CLIENT_NATS_URL"] = "tls://broker:4222"
	secure, err := Parse(nil, read)
	if err != nil || secure.ClientHTTP || !secure.ClientNATS || secure.ClientNATSOptions.URL != "tls://broker:4222" {
		t.Fatalf("unexpected NATS-only configuration: %t/%t %v", secure.ClientHTTP, secure.ClientNATS, err)
	}
	if _, err := Parse([]string{"--client-nats=typo"}, read); err == nil {
		t.Fatal("accepted an invalid transport switch")
	}
}
