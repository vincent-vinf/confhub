package clientnats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	sharedGroup    = "edge-shared"
	responderUser  = "confhub-responder"
	responderPass  = "fixture-responder"
	platformPass   = "fixture-platform"
	agentPass      = "fixture-agent"
	exampleRequest = `{"op":"get","data_id":"edge.yaml","tags":{"env":"gray"}}`
)

func TestRequirePasswordOptions(t *testing.T) {
	const secret = "fixture:p@ss word"
	valid := Options{URL: "nats://broker, nats://[::1]:4223", Subject: fixtureSubject, User: "responder", Password: secret}
	svc, err := New(valid)
	if err != nil {
		t.Fatal(err)
	}
	if svc.servers != "nats://broker:4222,nats://[::1]:4223" || svc.Subject() != fixtureSubject || svc.password != secret {
		t.Fatal("constructor changed credentials or did not normalize the broker list")
	}
	if got := brokerErrorLabel(errors.New("broker echoed " + secret)); got != "broker connection or protocol error" {
		t.Fatal("broker error contains peer-supplied detail")
	}
	cases := []struct {
		name string
		edit func(*Options)
		want string
	}{
		{"TLS URL", func(o *Options) { o.URL = "tls://broker:4222" }, "use nats://"},
		{"credentials in URL", func(o *Options) { o.URL = "nats://user:embedded-secret@broker:4222" }, "without credentials"},
		{"missing user", func(o *Options) { o.User = "" }, "requires a user and password"},
		{"missing password", func(o *Options) { o.Password = "" }, "requires a user and password"},
		{"subject in another namespace", func(o *Options) { o.Subject = "confhub.replication.v2" }, "confhub.client."},
		{"wildcard subject", func(o *Options) { o.Subject = "confhub.client.v2.*" }, "invalid business NATS request subject"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := valid
			tc.edit(&o)
			if _, err := New(o); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error mentioning %q", tc.want)
			} else if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "embedded-secret") {
				t.Fatal("validation error exposes a password")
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

// TestRealPasswordBroker exercises v2 and broker ACLs without certificates.
func TestRealPasswordBroker(t *testing.T) {
	address := startPasswordBroker(t)
	options := Options{URL: address, Subject: fixtureSubject, User: responderUser, Password: responderPass}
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
	connect := func(user, password string, extra ...nats.Option) (*nats.Conn, error) {
		opts := append([]nats.Option{nats.NoReconnect(), nats.UserInfo(user, password)}, extra...)
		return nats.Connect(address, opts...)
	}
	for _, identity := range [][2]string{{"", ""}, {options.User, "wrong-password"}, {options.User, agentPass}} {
		if conn, err := connect(identity[0], identity[1]); !errors.Is(err, nats.ErrAuthorization) {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("want broker authorization failure, got %v", err)
		}
	}
	invalid := options
	invalid.Password = "wrong-password"
	unauthed, err := New(invalid)
	if err != nil {
		t.Fatal(err)
	}
	if err := unauthed.serve(ctx, resolve); !errors.Is(err, nats.ErrAuthorization) || unauthed.Ready() {
		t.Fatalf("want broker authorization failure and not ready, got %v", err)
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

	platform, err := connect(platformGroup, platformPass)
	if err != nil {
		t.Fatal(err)
	}
	defer platform.Close()
	group := platformGroup
	got, err := read(platform, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+group+".REQ1")
	if err != nil || got != group+":edge.yaml" {
		t.Fatalf("site identity read = %q, %v", got, err)
	}
	if got, err := read(platform, "fleet", sharedGroup, "edge-redline-akf-strategy", "confhub.reply.v2.edge-01.read.fleet."+sharedGroup+".REQ1"); err != nil || got != sharedGroup+":edge-redline-akf-strategy" {
		t.Fatalf("site identity read of shared configuration = %q, %v", got, err)
	}
	// The broker permits the site to receive either group's replies, but the
	// responder must still reject a mailbox that differs from the request group.
	if _, err := read(platform, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+sharedGroup+".REQ2"); !errors.Is(err, nats.ErrTimeout) {
		t.Fatalf("want no response to a mailbox in a different group, got %v", err)
	}

	// nats.go accepts a denied subscription locally and reports the broker's
	// rejection asynchronously, so the denial has to be observed, not returned.
	violations := make(chan error, 4)
	agent, err := connect(agentGroup, agentPass, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		select {
		case violations <- err:
		default:
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	if got, err := read(agent, "fleet", agentGroup, "agent.yaml", "confhub.reply.v2.edge-01.read.fleet."+agentGroup+".REQ2"); err != nil || got != agentGroup+":agent.yaml" {
		t.Fatalf("agent read of its own group = %q, %v", got, err)
	}
	if err := agent.PublishRequest(fixtureSubject+".read.fleet."+group, "confhub.reply.v2.edge-01.read.fleet."+agentGroup+".REQ3", []byte(exampleRequest)); err != nil {
		t.Fatalf("unexpected local publish error: %v", err)
	}
	assertViolation := func(operation string) {
		t.Helper()
		select {
		case err := <-violations:
			if !strings.Contains(strings.ToLower(err.Error()), operation) {
				t.Fatalf("want broker rejection for %s, got %v", operation, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("broker did not reject %s", operation)
		}
	}
	assertViolation("publish")
	if _, err := agent.SubscribeSync("confhub.reply.v2.edge-01.read.fleet." + group + ".SNOOP"); err != nil {
		t.Fatalf("unexpected local subscription error: %v", err)
	}
	if err := agent.FlushWithContext(ctx); err != nil && !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("flush after a denied subscription: %v", err)
	}
	assertViolation("subscription")
	if _, err := agent.SubscribeSync("_INBOX.forbidden"); err != nil {
		t.Fatalf("unexpected local subscription error: %v", err)
	}
	assertViolation("subscription")

	// Re-establishing the subscription must use the same explicit credentials.
	previous := svc.connection.Load()
	previous.Close()
	for (svc.connection.Load() == previous || !svc.Ready()) && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if !svc.Ready() {
		t.Fatal("responder did not reconnect")
	}
	if got, err := read(platform, "fleet", group, "edge.yaml", "confhub.reply.v2.edge-01.read.fleet."+group+".REQ4"); err != nil || got != group+":edge.yaml" {
		t.Fatalf("site identity read after reconnect = %q, %v", got, err)
	}
}

func startPasswordBroker(t *testing.T) string {
	t.Helper()
	if address := os.Getenv("CONFHUB_TEST_CLIENT_NATS_URL"); address != "" {
		return address
	}
	binary, err := exec.LookPath("nats-server")
	if err != nil {
		t.Skip("nats-server is not on PATH")
	}
	dir := t.TempDir()
	conf := filepath.Join("..", "..", "deploy", "nats-acl.conf.example")
	cmd := exec.Command(binary, "-c", conf, "-a", "127.0.0.1", "-p", "-1", "--ports_file_dir", dir)
	cmd.Env = append(os.Environ(), "NATS_RESPONDER_PASSWORD="+responderPass, "NATS_EDGE_PASSWORD="+platformPass, "NATS_AGENT_PASSWORD="+agentPass)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ports := filepath.Join(dir, fmt.Sprintf("%s_%d.ports", filepath.Base(binary), cmd.Process.Pid))
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(ports)
		var info struct{ Nats []string }
		if err == nil && json.Unmarshal(data, &info) == nil && len(info.Nats) != 0 {
			return info.Nats[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("password broker did not report its bound port")
	return ""
}
