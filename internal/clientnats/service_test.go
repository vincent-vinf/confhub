package clientnats

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/vincent-vinf/confhub/internal/config"
)

const (
	fixtureSubject = "confhub.client.v2.edge-01"
	fixtureReply   = "confhub.reply.v2.edge-01.read.fleet.edge-01.abc123"
	platformGroup  = "edge-01"
	agentGroup     = "edge-01-agent"
	exampleRequest = `{"op":"get","data_id":"edge.yaml","tags":{"env":"gray"}}`
)

func TestRequireMTLSOptions(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		options Options
		want    string
	}{
		{"plaintext url", Options{URL: "nats://broker:4222", Subject: fixtureSubject, CAFile: ca, CertFile: ca, KeyFile: ca}, "tls://"},
		{"credentials in url", Options{URL: "tls://user:pw@broker:4222", Subject: fixtureSubject, CAFile: ca, CertFile: ca, KeyFile: ca}, "without credentials"},
		{"missing tls material", Options{URL: "tls://broker:4222", Subject: fixtureSubject}, "TLS CA"},
		{"subject without site", Options{URL: "tls://broker:4222", Subject: "confhub"}, "confhub.client."},
		{"subject in another namespace", Options{URL: "tls://broker:4222", Subject: "confhub.replication.v2"}, "confhub.client."},
		{"wildcard subject", Options{URL: "tls://broker:4222", Subject: "confhub.client.v2.*"}, "invalid business NATS request subject"},
		{"bad ca", Options{URL: "tls://broker:4222", Subject: fixtureSubject, CAFile: ca, CertFile: ca, KeyFile: ca}, "no PEM certificates"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.options); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

func TestReplyPrefix(t *testing.T) {
	for subject, want := range map[string]string{
		"confhub.client.v2.edge-01":   "confhub.reply.v2.edge-01",
		"confhub.client.v2.cloud":     "confhub.reply.v2.cloud",
		"confhub.client.v2.edge-02":   "confhub.reply.v2.edge-02",
		"confhub.client":              "confhub.reply",
		"confhub.client.v2.edge.01/x": "confhub.reply.v2.edge.01/x",
	} {
		got, err := replyPrefixFor(subject)
		if err != nil || got != want {
			t.Errorf("replyPrefixFor(%q) = %q, %v; want %q", subject, got, err, want)
		}
	}
	for _, subject := range []string{"confhub", "confhub.replication.v2", "other.client.v2"} {
		if _, err := replyPrefixFor(subject); err == nil {
			t.Errorf("replyPrefixFor(%q) accepted a non-client subject", subject)
		}
	}
}

func TestReadSubject(t *testing.T) {
	prefix := fixtureSubject + ".read."
	for subject, want := range map[string][2]string{
		prefix + "fleet.edge-01":         {"fleet", "edge-01"},
		prefix + "ts-edge.agent":         {"ts-edge", "agent"},
		prefix + "edge-01.edge-01-agent": {"edge-01", "edge-01-agent"},
	} {
		namespace, group, ok := readSubject(subject, prefix)
		if !ok || namespace != want[0] || group != want[1] {
			t.Errorf("readSubject(%q) = %q, %q, %t; want %v", subject, namespace, group, ok, want)
		}
	}
	for _, subject := range []string{
		prefix + "fleet",                           // one token
		prefix + "fleet.edge-01.extra",             // three tokens
		prefix + "fleet..edge-01",                  // empty token
		prefix + "fleet.ed ge",                     // invalid token
		prefix + "fleet.*",                         // wildcard
		fixtureSubject + ".fleet.edge-01",          // missing read token
		"confhub.client.v2.edge-02.read.f.edge-01", // another site
	} {
		if _, _, ok := readSubject(subject, prefix); ok {
			t.Errorf("readSubject(%q) accepted an invalid subject", subject)
		}
	}
}

func TestReplyAllowed(t *testing.T) {
	svc := &Service{subject: fixtureSubject, replyPrefix: "confhub.reply.v2.edge-01"}
	for reply, want := range map[string]bool{
		"confhub.reply.v2.edge-01.read.fleet.edge-01.REQ1":                        true,
		"confhub.reply.v2.edge-01.read.fleet.edge-01.conn_1.REQ2":                 true,
		"confhub.reply.v2.edge-01.read.fleet.edge-01":                             false, // no request token
		"confhub.reply.v2.edge-01.read.fleet.edge-01-agent.REQ1":                  false, // another group
		"confhub.reply.v2.edge-01.read.fleet.cloud.REQ1":                          false, // another group
		"confhub.reply.v2.edge-02.read.fleet.edge-01.REQ1":                        false, // another site
		"confhub.reply.v2.edge-01.read.fleet.edge-01.REQ1.extra":                  true,  // two-token inbox suffix
		"confhub.reply.v2.edge-01.read.fleet.edge-01.REQ1.extra.more":             false, // three tokens
		"_INBOX.confhub.edge-01.REQ1":                                             false, // legacy inbox
		"confhub.reply.v2.edge-01.read.fleet.edge-01." + strings.Repeat("x", 200): false,
	} {
		if got := svc.replyAllowed(reply, "fleet", "edge-01"); got != want {
			t.Errorf("replyAllowed(%q) = %t; want %t", reply, got, want)
		}
	}
}

func TestDecodeRequest(t *testing.T) {
	cases := []struct {
		name, body string
		ok         bool
	}{
		{"get", exampleRequest, true},
		{"get without tags", `{"op":"get","data_id":"edge.yaml"}`, true},
		{"digest", `{"op":"digest","data_ids":["a.yaml","b.yaml"]}`, true},
		{"missing op", `{"data_id":"edge.yaml"}`, false},
		{"unknown op", `{"op":"watch","data_id":"edge.yaml"}`, false},
		{"group in body", `{"op":"get","data_id":"edge.yaml","group":"cloud"}`, false},
		{"namespace in body", `{"op":"get","data_id":"edge.yaml","namespace":"cloud"}`, false},
		{"digest with data_id", `{"op":"digest","data_id":"a","data_ids":["b"]}`, false},
		{"digest without keys", `{"op":"digest","data_ids":[]}`, false},
		{"digest over the batch limit", `{"op":"digest","data_ids":[` + strings.Repeat(`"a",`, 64) + `"b"]}`, false},
		{"trailing json", exampleRequest + ` {}`, false},
		{"invalid json", `{`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, ok := decodeRequest([]byte(tc.body))
			if ok != tc.ok {
				t.Fatalf("decodeRequest(%s) ok=%t; want %t", tc.body, ok, tc.ok)
			}
			if ok && body.Op == "get" && body.DataID == "" {
				t.Fatal("decoded a get without a data id")
			}
		})
	}
}

func TestRespondEnvelope(t *testing.T) {
	const brokerLimit = 1 << 20
	cases := []struct {
		name     string
		body     string
		result   config.Effective
		err      error
		limit    int
		status   string
		resolved bool
	}{
		{name: "ok", body: exampleRequest, result: config.Effective{Sequence: 42, Revision: 2, Content: "value"}, status: "ok", resolved: true},
		{name: "deleted", body: exampleRequest, result: config.Effective{Sequence: 43, Deleted: true}, status: "ok", resolved: true},
		{name: "not found", body: exampleRequest, err: config.ErrNotFound, status: "unavailable", resolved: true},
		{name: "denied", body: exampleRequest, err: ErrForbidden, status: "forbidden", resolved: true},
		{name: "unauthorized", body: exampleRequest, err: ErrUnauthorized, status: "unauthorized", resolved: true},
		{name: "invalid request", body: `{"op":"get"}`, status: "bad_request"},
		{name: "too large for the broker", body: exampleRequest, result: config.Effective{Content: strings.Repeat("g", 1000)}, limit: 1024, status: "too_large", resolved: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.limit
			if limit == 0 {
				limit = brokerLimit
			}
			calls := 0
			resolve := func(_ context.Context, key config.Key, tags map[string]string) (config.Effective, error) {
				calls++
				want := config.Key{Namespace: "fleet", Group: platformGroup, Name: "edge.yaml"}
				if key != want || tags["env"] != "gray" {
					t.Fatalf("unexpected resolver inputs: %+v, %v", key, tags)
				}
				value := tc.result
				value.Key = key
				return value, tc.err
			}
			var data []byte
			publishes := 0
			respond(t.Context(), &nats.Msg{Reply: fixtureReply, Data: []byte(tc.body)}, "fleet", platformGroup, resolve, int64(limit),
				func(subject string, payload []byte) error {
					publishes++
					if subject != fixtureReply || int64(len(payload)) > int64(limit) {
						t.Fatalf("invalid publish: subject %q, size %d", subject, len(payload))
					}
					data = payload
					return nil
				})
			if publishes != 1 || calls > 1 || (calls == 1) != tc.resolved {
				t.Fatalf("got %d publishes and %d resolver calls, want one publish and resolved=%t", publishes, calls, tc.resolved)
			}
			got := decodeEnvelope(t, data, tc.status)
			if got != nil && got.Key != (config.Key{Namespace: "fleet", Group: platformGroup, Name: "edge.yaml"}) {
				t.Fatalf("snapshot key moved: %+v", got.Key)
			}
		})
	}
}

func TestRespondDigest(t *testing.T) {
	body, ok := decodeRequest([]byte(`{"op":"digest","data_ids":["a","b"]}`))
	if !ok {
		t.Fatal("digest body rejected")
	}
	resolve := func(_ context.Context, key config.Key, _ map[string]string) (config.Effective, error) {
		if key.Namespace != "fleet" || key.Group != platformGroup {
			t.Fatalf("digest moved the group: %+v", key)
		}
		return config.Effective{Key: key, Sequence: int64(len(key.Name)), Revision: 1}, nil
	}
	var data []byte
	respondDigest(t.Context(), &nats.Msg{Reply: fixtureReply, Data: []byte(`{"op":"digest","data_ids":["a","b"]}`)}, body, "fleet", platformGroup, resolve, 1<<20,
		func(subject string, payload []byte) error {
			data = payload
			return nil
		})
	var got digestResponse
	if err := json.Unmarshal(data, &got); err != nil || got.Status != "ok" || len(got.Entries) != 2 {
		t.Fatalf("unexpected digest response %s (%v)", data, err)
	}
}

func decodeEnvelope(t *testing.T, data []byte, status string) *config.Effective {
	t.Helper()
	var got struct {
		Status   string            `json:"status"`
		Snapshot *config.Effective `json:"snapshot"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("invalid JSON envelope (%d bytes): %v", len(data), err)
	}
	if got.Status != status || (got.Snapshot != nil) != (status == "ok") {
		t.Fatalf("got status %q, snapshot present=%t; want status %q", got.Status, got.Snapshot != nil, status)
	}
	return got.Snapshot
}

// TestRealMTLSBroker runs against a broker that enforces the design: the site
// identity may read its own group, the agent identity may read only the agent
// group, and neither may receive another group's reply. It needs a broker plus
// a certificate directory holding ca.crt, confhub.crt/key and, for the agent
// checks, edge-01-agent.crt/key.
func TestRealMTLSBroker(t *testing.T) {
	address, dir := os.Getenv("CONFHUB_TEST_CLIENT_NATS_URL"), os.Getenv("CONFHUB_TEST_CLIENT_NATS_CERTS")
	if address == "" || dir == "" {
		t.Skip("set CONFHUB_TEST_CLIENT_NATS_URL and CONFHUB_TEST_CLIENT_NATS_CERTS")
	}
	options := Options{URL: address, Subject: fixtureSubject, CAFile: filepath.Join(dir, "ca.crt"), CertFile: filepath.Join(dir, "confhub.crt"), KeyFile: filepath.Join(dir, "confhub.key")}
	svc, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resolve := func(ctx context.Context, key config.Key, tags map[string]string) (config.Effective, error) {
		if key.Name == "concurrent" {
			select {
			case <-ctx.Done():
				return config.Effective{}, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		value := config.Effective{Key: key, Sequence: 42, Revision: 2, Format: "text", Content: key.Group + ":" + key.Name}
		switch key.Name {
		case "missing":
			value.Deleted, value.Content = true, ""
		case "oversize":
			value.Content = strings.Repeat("\n", 600000) // 1.2 MiB once JSON-escaped
		}
		return value, nil
	}
	stop := make(chan struct{})
	go func() { defer close(stop); svc.Run(ctx, resolve) }()
	defer func() { cancel(); <-stop }()
	for !svc.Ready() && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if !svc.Ready() {
		t.Fatal("responder did not become ready")
	}
	connect := func(role string, extra ...nats.Option) (*nats.Conn, error) {
		pair, err := tlsPair(dir, role)
		if err != nil {
			return nil, err
		}
		roots, err := loadRoots(options.CAFile)
		if err != nil {
			return nil, err
		}
		options := append([]nats.Option{nats.NoReconnect(), nats.Secure(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{pair}})}, extra...)
		return nats.Connect(address, options...)
	}
	read := func(conn *nats.Conn, namespace, group, name, reply string) (string, error) {
		sub, err := conn.SubscribeSync(reply)
		if err != nil {
			return "", err
		}
		defer func() { _ = sub.Unsubscribe() }()
		body := `{"op":"get","data_id":"` + name + `"}`
		if err := conn.PublishRequest(fixtureSubject+".read."+namespace+"."+group, reply, []byte(body)); err != nil {
			return "", err
		}
		if err := conn.FlushWithContext(ctx); err != nil {
			return "", err
		}
		msg, err := sub.NextMsg(2 * time.Second)
		if err != nil {
			return "", err
		}
		var envelope struct {
			Status   string            `json:"status"`
			Snapshot *config.Effective `json:"snapshot"`
		}
		if err := json.Unmarshal(msg.Data, &envelope); err != nil || envelope.Snapshot == nil {
			return "", errors.New("unexpected reply")
		}
		return envelope.Snapshot.Content, nil
	}

	platform, err := connect("confhub")
	if err != nil {
		t.Fatal(err)
	}
	defer platform.Close()
	group := platformGroup
	got, err := read(platform, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+group+".REQ1")
	if err != nil || got != group+":edge.yaml" {
		t.Fatalf("site identity read = %q, %v", got, err)
	}
	// The responder must never answer a reply address outside the asked group.
	if _, err := read(platform, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+agentGroup+".REQ1"); err == nil {
		t.Fatal("responder answered a reply in another group")
	}

	// nats.go accepts a denied subscription locally and reports the broker's
	// rejection asynchronously, so the denial has to be observed, not returned.
	violations := make(chan error, 4)
	agent, err := connect("edge-01-agent", nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		select {
		case violations <- err:
		default:
		}
	}))
	if err != nil {
		t.Skipf("agent identity fixture missing: %v", err)
	}
	defer agent.Close()
	if got, err := read(agent, "fleet", agentGroup, "agent.yaml", "confhub.reply.v2.edge-01.read.fleet."+agentGroup+".REQ2"); err != nil || got != agentGroup+":agent.yaml" {
		t.Fatalf("agent read of its own group = %q, %v", got, err)
	}
	if _, err := read(agent, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+group+".REQ3"); err == nil {
		t.Fatal("agent identity read a configuration group it was not granted")
	}
	if _, err := agent.SubscribeSync("confhub.reply.v2.edge-01.read.fleet." + group + ".SNOOP"); err != nil {
		t.Fatalf("unexpected local subscription error: %v", err)
	}
	if err := agent.FlushWithContext(ctx); err != nil && !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("flush after a denied subscription: %v", err)
	}
	select {
	case err := <-violations:
		if !strings.Contains(strings.ToLower(err.Error()), "subscription") {
			t.Fatalf("unexpected broker error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("broker accepted an agent subscription to the site reply space")
	}
}
func tlsPair(dir, role string) (tls.Certificate, error) {
	return tls.LoadX509KeyPair(filepath.Join(dir, role+".crt"), filepath.Join(dir, role+".key"))
}

func loadRoots(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("CA contains no PEM certificates")
	}
	return roots, nil
}
