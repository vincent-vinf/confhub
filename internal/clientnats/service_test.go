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
	exampleUser     = "d5281167-6faf-46b7-adf7-ef2aa14c91c8"
	anotherUser     = "51c7024c-04a3-4505-a8d6-65054c7a58b7"
	fixtureAccounts = "example_app:" + exampleUser + ",another_app:" + anotherUser
	exampleRequest  = `{"key":{"namespace":"public","group":"DEFAULT_GROUP","name":"svc"},"tags":{"env":"gray"}}`
	exampleSubject  = DefaultSubject + ".example_app"
	exampleInbox    = "_INBOX.confhub.example_app"
	exampleReply    = exampleInbox + ".connection.request"
	anotherSubject  = DefaultSubject + ".another_app"
	anotherInbox    = "_INBOX.confhub.another_app"
)

func TestRequireMTLSOptions(t *testing.T) {
	for _, options := range []Options{
		{URL: "nats://broker:4222", Subject: DefaultSubject},
		{URL: "tls://user:secret@broker:4222", Subject: DefaultSubject},
		{URL: "tls://broker:4222,nats://backup:4222", Subject: DefaultSubject},
		{URL: "tls://broker:4222", Subject: DefaultSubject, CAFile: "ca", CertFile: "cert"},
		{URL: "tls://broker:4222", Subject: "client.>"},
	} {
		if _, err := New(options); err == nil {
			t.Errorf("expected invalid options to fail: %+v", options)
		}
	}
}

func TestParseAccounts(t *testing.T) {
	accounts, err := parseAccounts(fixtureAccounts)
	if err != nil || len(accounts) != 2 || accounts["example_app"] != exampleUser || accounts["another_app"] != anotherUser {
		t.Fatalf("wrong accounts: %v, %v", accounts, err)
	}
	for _, bad := range []string{"", "example_app", "example_app:reader", "bad.app:" + exampleUser,
		"example_app:00000000-0000-0000-0000-000000000000", fixtureAccounts + ",example_app:" + anotherUser, fixtureAccounts + ","} {
		if _, err := parseAccounts(bad); err == nil {
			t.Errorf("accepted invalid account binding %q", bad)
		}
	}
}

func TestReplyApp(t *testing.T) {
	for _, tc := range []struct{ subject, reply, want string }{
		{exampleSubject, exampleReply, "example_app"},
		{anotherSubject, anotherInbox + ".conn-_1.REQ9", "another_app"},
		{exampleSubject, anotherInbox + ".connection.request", ""},
		{exampleSubject, exampleInbox + "_extra.connection.request", ""},
		{exampleSubject, "_INBOX.example_app.connection.request", ""},
		{exampleSubject, exampleInbox + ".connection", "example_app"},
		{anotherSubject, anotherInbox + ".request", "another_app"},
		{exampleSubject, exampleReply + ".extra", ""},
		{exampleSubject, exampleInbox + "..request", ""},
		{exampleSubject, exampleInbox + ".*.request", ""},
		{exampleSubject, exampleInbox + ".connection.*", ""},
		{exampleSubject, exampleInbox + ".connection.>", ""},
		{exampleSubject, exampleInbox + ".connection.req+uest", ""},
		{exampleSubject, exampleInbox + "." + strings.Repeat("x", 192) + ".request", ""},
		{exampleSubject + ".extra", exampleReply, ""},
		{"other.client.v1.get.example_app", exampleReply, ""},
	} {
		if app, ok := replyApp(tc.subject, DefaultSubject+".", tc.reply); ok != (tc.want != "") || ok && app != tc.want {
			t.Errorf("replyApp(%q, %q) = %q, %t; want %q", tc.subject, tc.reply, app, ok, tc.want)
		}
	}
}

func TestResponseEnvelope(t *testing.T) {
	const brokerLimit = 1 << 20
	for _, tc := range []struct {
		name, request, content, status string
		err                            error
		resolved, deleted              bool
		limit                          int64
	}{
		{name: "snapshot", content: strings.Repeat("gray", 150000), status: "ok", resolved: true},
		{name: "tombstone", status: "ok", resolved: true, deleted: true},
		{name: "unauthorized", status: "unauthorized", err: ErrUnauthorized, resolved: true},
		{name: "forbidden", status: "forbidden", err: ErrForbidden, resolved: true},
		{name: "unavailable", status: "unavailable", err: errors.New("storage down"), resolved: true},
		{name: "invalid tags", status: "bad_request", err: config.ErrInvalid, resolved: true},
		{name: "username", request: strings.TrimSuffix(exampleRequest, "}") + `,"username":"reader"}`, status: "bad_request"},
		{name: "password", request: strings.TrimSuffix(exampleRequest, "}") + `,"password":"secret"}`, status: "bad_request"},
		{name: "user ID", request: strings.TrimSuffix(exampleRequest, "}") + `,"user_id":"` + anotherUser + `"}`, status: "bad_request"},
		{name: "trailing JSON", request: exampleRequest + ` {}`, status: "bad_request"},
		{name: "broker size after escaping", content: strings.Repeat("\n", 600000), status: "too_large", resolved: true},
		{name: "broker size", content: strings.Repeat("g", 1000), status: "too_large", resolved: true, limit: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := tc.request
			if request == "" {
				request = exampleRequest
			}
			limit := tc.limit
			if limit == 0 {
				limit = brokerLimit
			}
			calls := 0
			resolve := func(_ context.Context, key config.Key, tags map[string]string, userID string) (config.Effective, error) {
				calls++
				if key != (config.Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "svc"}) || tags["env"] != "gray" || userID != exampleUser {
					t.Fatalf("unexpected resolver inputs: %+v, %v, %q", key, tags, userID)
				}
				return config.Effective{Key: key, Sequence: 42, Deleted: tc.deleted, Content: tc.content}, tc.err
			}
			var data []byte
			publishes := 0
			respond(t.Context(), &nats.Msg{Reply: exampleReply, Data: []byte(request)}, exampleUser, resolve, limit, func(subject string, payload []byte) error {
				publishes++
				if subject != exampleReply || int64(len(payload)) > limit {
					t.Fatalf("invalid publish: subject %q, size %d", subject, len(payload))
				}
				data = payload
				return nil
			})
			if publishes != 1 || calls > 1 || (calls == 1) != tc.resolved {
				t.Fatalf("got %d publishes and %d resolver calls, want one publish and resolved=%t", publishes, calls, tc.resolved)
			}
			got := decodeEnvelope(t, data, tc.status)
			if got != nil && (got.Content != tc.content || got.Deleted != tc.deleted || got.Sequence != 42 || got.Key.Name != "svc") {
				t.Fatal("incorrect snapshot in response")
			}
		})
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

// Run against deploy/nats-acl.conf.example with an actual broker. This
// distinguishes encryption from mutual authentication and verifies isolation.
func TestRealMTLSBroker(t *testing.T) {
	address, dir := os.Getenv("CONFHUB_TEST_CLIENT_NATS_URL"), os.Getenv("CONFHUB_TEST_CLIENT_NATS_CERTS")
	if address == "" || dir == "" {
		t.Skip("set CONFHUB_TEST_CLIENT_NATS_URL and CONFHUB_TEST_CLIENT_NATS_CERTS")
	}
	options := Options{URL: address, Subject: DefaultSubject, CAFile: filepath.Join(dir, "ca.crt"), CertFile: filepath.Join(dir, "confhub.crt"), KeyFile: filepath.Join(dir, "confhub.key"), Accounts: fixtureAccounts}
	svc, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	arrived := make(chan string, 2)
	release := make(chan struct{})
	resolve := func(ctx context.Context, key config.Key, tags map[string]string, userID string) (config.Effective, error) {
		if key.Name == "concurrent" {
			select {
			case arrived <- tags["env"]:
			case <-ctx.Done():
				return config.Effective{}, ctx.Err()
			}
			select {
			case <-release:
			case <-ctx.Done():
				return config.Effective{}, ctx.Err()
			}
		}
		value := config.Effective{Key: key, Sequence: 42, Revision: 2, Format: "text", Content: userID + ":" + tags["env"]}
		switch key.Name {
		case "missing":
			value.Deleted, value.Content = true, ""
		case "large":
			value.Content = strings.Repeat(tags["env"], 150000)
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
	secure := func(role string, trusted bool) *tls.Config {
		roots := x509.NewCertPool()
		if trusted {
			ca, err := os.ReadFile(options.CAFile)
			if err != nil || !roots.AppendCertsFromPEM(ca) {
				t.Fatal("could not load test CA", err)
			}
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
		if role != "" {
			pair, err := tls.LoadX509KeyPair(filepath.Join(dir, role+".crt"), filepath.Join(dir, role+".key"))
			if err != nil {
				t.Fatal(err)
			}
			tlsConfig.Certificates = []tls.Certificate{pair}
		}
		return tlsConfig
	}
	// A valid business client certificate is not a valid responder identity.
	clientOnly := options
	clientOnly.CertFile = filepath.Join(dir, "example_app.crt")
	clientOnly.KeyFile = filepath.Join(dir, "example_app.key")
	unauthorized, err := New(clientOnly)
	if err != nil {
		t.Fatal(err)
	}
	check, finish := context.WithTimeout(ctx, time.Second)
	err = unauthorized.serve(check, resolve)
	finish()
	if !errors.Is(err, nats.ErrPermissionViolation) || unauthorized.Ready() {
		t.Fatalf("expected responder subscription to be denied, got %v", err)
	}
	for _, tc := range []struct {
		role    string
		trusted bool
	}{{"", true}, {"unmapped", true}, {"example_app", false}} {
		if conn, err := nats.Connect(address, nats.NoReconnect(), nats.Timeout(time.Second), nats.Secure(secure(tc.role, tc.trusted))); err == nil {
			conn.Close()
			t.Fatalf("unexpected successful connection with cert %q, trust=%v", tc.role, tc.trusted)
		}
	}
	connect := func(app, prefix string, opts ...nats.Option) *nats.Conn {
		t.Helper()
		conn, err := nats.Connect(address, append([]nats.Option{nats.NoReconnect(), nats.Secure(secure(app, true)),
			nats.PermissionErrOnSubscribe(true), nats.CustomInboxPrefix(prefix)}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	denials := make(chan error, 4)
	conn := connect("example_app", exampleInbox, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { denials <- err }))
	peer := connect("example_app", exampleInbox)
	victim := connect("another_app", anotherInbox)
	subscribe := func(client *nats.Conn, reply string) *nats.Subscription {
		t.Helper()
		sub, err := client.SubscribeSync(reply)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		if err := client.FlushTimeout(time.Second); err != nil {
			t.Fatal(err)
		}
		return sub
	}
	victimReply := anotherInbox + ".connection.request"
	if sub, err := conn.SubscribeSync(victimReply); err != nil {
		if !errors.Is(err, nats.ErrPermissionViolation) {
			t.Fatalf("unexpected cross-app subscription error: %v", err)
		}
	} else {
		defer sub.Unsubscribe()
		if _, err := sub.NextMsg(time.Second); !errors.Is(err, nats.ErrPermissionViolation) {
			t.Fatalf("expected cross-app subscription to be denied, got %v", err)
		}
	}
	victimSub := subscribe(victim, victimReply)
	// NATS accepts '+', but it is invalid in a ConfHub inbox token.
	malformedReply := exampleInbox + ".connection.req+uest"
	malformedSub := subscribe(conn, malformedReply)
	for _, request := range []struct{ subject, reply string }{
		{exampleSubject, victimReply}, // The broker accepts the request, not the foreign response.
		{exampleSubject, malformedReply},
	} {
		if err := conn.PublishRequest(request.subject, request.reply, []byte(exampleRequest)); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []*nats.Subscription{victimSub, malformedSub} {
		if _, err := sub.NextMsg(250 * time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
			t.Fatalf("expected no reply to %q, got %v", sub.Subject, err)
		}
	}
	if err := conn.PublishRequest(anotherSubject, victimReply, []byte(exampleRequest)); err != nil {
		t.Fatal(err)
	}
	// The broker reports publish permission violations asynchronously.
	aclTimer := time.NewTimer(time.Second)
	defer aclTimer.Stop()
acl:
	for {
		select {
		case err := <-denials:
			if errors.Is(err, nats.ErrPermissionViolation) && strings.Contains(err.Error(), anotherSubject) {
				break acl
			}
		case <-aclTimer.C:
			t.Fatal("broker did not report the cross-app publish denial")
		}
	}

	request := func(client *nats.Conn, subject, body, status string) *config.Effective {
		t.Helper()
		msg, err := client.RequestWithContext(ctx, subject, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return decodeEnvelope(t, msg.Data, status)
	}
	if got := request(victim, anotherSubject, exampleRequest, "ok"); got.Content != anotherUser+":gray" {
		t.Fatalf("wrong account for another_app: %+v", got)
	}
	if got := request(conn, exampleSubject, strings.Replace(exampleRequest, `"svc"`, `"missing"`, 1), "ok"); !got.Deleted || got.Sequence != 42 {
		t.Fatalf("NATS read did not preserve the tombstone: %+v", got)
	}
	request(conn, exampleSubject, strings.TrimSuffix(exampleRequest, "}")+`,"password":"secret"}`, "bad_request")
	if got := request(conn, exampleSubject, strings.Replace(exampleRequest, `"svc"`, `"large"`, 1), "ok"); got.Content != strings.Repeat("gray", 150000) {
		t.Fatal("large tagged snapshot did not arrive in one native reply")
	}
	request(conn, exampleSubject, strings.Replace(exampleRequest, `"svc"`, `"oversize"`, 1), "too_large")

	// A digest answers with revisions only, in request order. A broker ACL that
	// predates the subject denies it, which must not fail the read assertions.
	digestSubject := DefaultSubject + ".digest.example_app"
	digestRequest := `{"keys":[{"namespace":"public","group":"DEFAULT_GROUP","name":"svc"},{"namespace":"public","group":"DEFAULT_GROUP","name":"missing"}],"tags":{"env":"gray"}}`
	digestCtx, finishDigest := context.WithTimeout(ctx, time.Second)
	msg, err := conn.RequestWithContext(digestCtx, digestSubject, []byte(digestRequest))
	finishDigest()
	switch {
	case errors.Is(err, nats.ErrNoResponders), errors.Is(err, nats.ErrPermissionViolation), errors.Is(err, context.DeadlineExceeded):
		t.Log("broker ACL does not grant the digest subject; skipping digest assertions")
	case err != nil:
		t.Fatal(err)
	default:
		var digest digestResponse
		if json.Unmarshal(msg.Data, &digest) != nil || digest.Status != "ok" || len(digest.Entries) != 2 {
			t.Fatalf("wrong digest envelope: %s", msg.Data)
		}
		if digest.Entries[0].Sequence != 42 || digest.Entries[0].ID != "" || digest.Entries[1].Deleted != true {
			t.Fatalf("wrong digest entries: %+v", digest.Entries)
		}
		for _, body := range []string{`{"keys":[]}`, `{"keys":[],"user_id":"` + anotherUser + `"}`, `{"keys":[]} {}`} {
			reply, err := conn.RequestWithContext(ctx, digestSubject, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(reply.Data), "bad_request") {
				t.Fatalf("digest accepted %q: %s", body, reply.Data)
			}
		}
	}

	type result struct {
		msg *nats.Msg
		err error
	}
	results := make([]chan result, 2)
	for i, client := range []*nats.Conn{conn, peer} {
		results[i] = make(chan result, 1)
		body := strings.Replace(exampleRequest, `"svc"`, `"concurrent"`, 1)
		if i == 1 {
			body = strings.Replace(body, `"gray"`, `"green"`, 1)
		}
		go func() {
			msg, err := client.RequestWithContext(ctx, exampleSubject, []byte(body))
			results[i] <- result{msg, err}
		}()
	}
	seen := make(map[string]bool)
	for range results {
		select {
		case tag := <-arrived:
			seen[tag] = true
		case <-ctx.Done():
			t.Fatal("same-cert requests did not both reach the resolver")
		}
	}
	if !seen["gray"] || !seen["green"] {
		t.Fatalf("unexpected concurrent request tags: %v", seen)
	}
	close(release)
	for i, tag := range []string{"gray", "green"} {
		got := <-results[i]
		if got.err != nil {
			t.Fatal(got.err)
		}
		if snap := decodeEnvelope(t, got.msg.Data, "ok"); snap.Content != exampleUser+":"+tag {
			t.Fatalf("agent %d got the wrong response: %+v", i, snap)
		}
	}
}

func TestDigestEnvelope(t *testing.T) {
	keys := []config.Key{
		{Namespace: "public", Group: "DEFAULT_GROUP", Name: "one"},
		{Namespace: "public", Group: "DEFAULT_GROUP", Name: "two"},
	}
	encode := func(t *testing.T, request digestRequest) string {
		t.Helper()
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	tooMany := make([]config.Key, maxDigestKeys+1)
	for i := range tooMany {
		tooMany[i] = config.Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "key"}
	}
	for _, tc := range []struct {
		name    string
		request string
		status  string
		err     error
		limit   int64
	}{
		{name: "digest", status: "ok"},
		{name: "unauthorized", status: "unauthorized", err: ErrUnauthorized},
		{name: "forbidden", status: "forbidden", err: ErrForbidden},
		{name: "unavailable", status: "unavailable", err: errors.New("storage down")},
		{name: "invalid tags", status: "bad_request", err: config.ErrInvalid},
		{name: "no keys", status: "bad_request", request: encode(t, digestRequest{})},
		{name: "too many keys", status: "bad_request", request: encode(t, digestRequest{Keys: tooMany})},
		{name: "unknown field", status: "bad_request", request: encode(t, digestRequest{Keys: keys})[:len(encode(t, digestRequest{Keys: keys}))-1] + `,"user_id":"` + anotherUser + `"}`},
		{name: "trailing JSON", status: "bad_request", request: encode(t, digestRequest{Keys: keys}) + ` {}`},
		{name: "invalid key", status: "bad_request", request: encode(t, digestRequest{Keys: []config.Key{{Namespace: "public", Group: "DEFAULT_GROUP"}}})},
		{name: "reply too large", status: "unavailable", limit: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := tc.request
			if request == "" {
				request = encode(t, digestRequest{Keys: keys, Tags: map[string]string{"env": "gray"}})
			}
			limit := tc.limit
			if limit == 0 {
				limit = 1 << 20
			}
			calls := 0
			resolve := func(_ context.Context, key config.Key, tags map[string]string, userID string) (config.Effective, error) {
				calls++
				if userID != exampleUser {
					t.Fatalf("unexpected user %q", userID)
				}
				return config.Effective{Key: key, Sequence: 42, Revision: 3, ID: "cfg", Content: strings.Repeat("content", 1000)}, tc.err
			}
			var data []byte
			respondDigest(t.Context(), &nats.Msg{Reply: exampleReply, Data: []byte(request)}, exampleUser, resolve, limit, func(subject string, payload []byte) error {
				if subject != exampleReply || int64(len(payload)) > limit {
					t.Fatalf("invalid publish: subject %q, size %d", subject, len(payload))
				}
				data = payload
				return nil
			})
			var got digestResponse
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("invalid JSON envelope: %v", err)
			}
			if got.Status != tc.status {
				t.Fatalf("got status %q, want %q", got.Status, tc.status)
			}
			if tc.status != "ok" {
				if got.Entries != nil {
					t.Fatal("failed digest carried entries")
				}
				return
			}
			// Metadata only: the content of every resolved key stays on the server.
			if strings.Contains(string(data), "content") || len(got.Entries) != len(keys) {
				t.Fatalf("digest must carry metadata for %d keys, got %d entries: %s", len(keys), len(got.Entries), data)
			}
			for i, entry := range got.Entries {
				if entry.Sequence != 42 || entry.Revision != 3 || entry.ID != "cfg" || entry.Deleted {
					t.Fatalf("entry %d = %+v", i, entry)
				}
			}
		})
	}
}
