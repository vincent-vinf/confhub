package confhub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestNATSBrokerDenialsAreNotAvailabilityErrors(t *testing.T) {
	for _, test := range []struct{ broker, want error }{
		{fmt.Errorf("publish: %w", nats.ErrPermissionViolation), ErrForbidden},
		{nats.ErrAuthorization, ErrUnauthorized},
		{nats.ErrAuthRevoked, ErrUnauthorized},
		{nats.ErrAuthExpired, ErrUnauthorized},
		{nats.ErrAccountAuthExpired, ErrUnauthorized},
		{nats.ErrNoResponders, nil},
		{nats.ErrTimeout, nil},
		{nil, nil},
	} {
		if got := natsDenial(test.broker); got != test.want {
			t.Errorf("natsDenial(%v) = %v, want %v", test.broker, got, test.want)
		}
	}
}

func TestNATSOptionValidation(t *testing.T) {
	// HTTP mode must reject both old and new NATS broker URL schemes.
	for _, options := range []Options{
		{Addresses: []string{"tls://broker"}},
		{Addresses: []string{"nats://broker"}},
	} {
		if client, err := New(options); err == nil || !strings.Contains(err.Error(), "Options.NATS") {
			if client != nil {
				client.Stop()
			}
			t.Errorf("expected transport mismatch for %v, got %v", options.Addresses, err)
		}
	}

	// ConnectNATS owns every check that needs to dial, including addresses.
	ctx := context.Background()
	for _, addresses := range [][]string{{"https://server"}, {"nats://broker", "https://server"}, {"broker:4222"}, {}} {
		if conn, err := ConnectNATS(ctx, addresses, time.Second, NATSOptions{User: "example", Password: "example-secret"}); err == nil {
			conn.Close()
			t.Errorf("expected NATS address rejection for %v", addresses)
		}
	}

	for _, options := range []Options{
		{Account: "user"}, {Username: "user"}, {Password: "password"},
		{Username: "user", Password: "password"},
	} {
		options.Addresses = []string{"nats://broker"}
		options.NATS = &NATSOptions{}
		if c, err := New(options); err == nil || !strings.Contains(err.Error(), "credentials") {
			if c != nil {
				c.Stop()
			}
			t.Errorf("expected NATS credential rejection, got %v", err)
		}
	}

	for _, address := range []string{"broker:4222", "tls://user:secret@broker", "http://broker:4222", "wss://broker:4222", "nats://user@broker", "nats://user:example-secret@broker", "nats://broker?", "nats://broker/path", "nats://broker,nats://other", "nats://broker:65536"} {
		if _, err := natsAddress(address); err == nil {
			t.Errorf("accepted address %q", address)
		}
	}
	if address, err := natsAddress("nats://[::1]"); err != nil || address != "nats://[::1]:4222" {
		t.Fatalf("IPv6 default port: %q, %v", address, err)
	}
	if address, err := natsAddress("tls://broker/"); err != nil || address != "tls://broker:4222" {
		t.Fatalf("TLS default port: %q, %v", address, err)
	}
	if _, err := ConnectNATS(ctx, []string{"nats://broker", "tls://broker"}, time.Second, NATSOptions{}); err == nil || !strings.Contains(err.Error(), "one TLS mode") {
		t.Fatalf("mixed TLS and plaintext addresses must be rejected before dialing: %v", err)
	}
	for _, tc := range []struct {
		options NATSOptions
		want    string
	}{
		{NATSOptions{User: "example", Subject: "confhub.client.v2.edge-01"}, "User and Password"},
		{NATSOptions{Password: "example-secret", Subject: "confhub.client"}, "User and Password"},
		{NATSOptions{CertFile: "no-key"}, "CertFile and KeyFile"},
		{NATSOptions{CAFile: "missing-ca.pem"}, "CAFile"},
		{NATSOptions{Subject: "confhub.client.v2." + strings.Repeat("a", 111)}, "subject"},
		{NATSOptions{Subject: "custom.>"}, "subject"},
		{NATSOptions{Subject: "custom..get"}, "subject"},
		{NATSOptions{Subject: "custom. get"}, "subject"},
		{NATSOptions{Subject: "custom.get+post"}, "subject"},
		{NATSOptions{Subject: "_INBOX.app"}, "subject"},
		{NATSOptions{Subject: "a." + strings.Repeat("a", 127)}, "subject"},
		{NATSOptions{Subject: "a." + strings.Repeat("b", 126)}, "confhub.client"},
		{NATSOptions{Subject: "confhub.client.*"}, "subject"},
		{NATSOptions{Subject: "Confhub.client.v2"}, "confhub.client"},
		{NATSOptions{Subject: "confhub.client.a\n"}, "subject"},
		{NATSOptions{PollInterval: 99 * time.Millisecond}, "poll interval"},
	} {
		conn, err := ConnectNATS(ctx, []string{"nats://broker"}, time.Second, tc.options)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			if conn != nil {
				conn.Close()
			}
			t.Errorf("expected error mentioning %q, got %v", tc.want, err)
		}
		if err != nil && strings.Contains(err.Error(), "example-secret") {
			t.Error("validation exposed the password")
		}
	}
}

func TestNATSHandshakeHonorsConfiguredPlaintextAndIdentity(t *testing.T) {
	for _, test := range []struct {
		info string
		want error
	}{
		{"INFO {}\r\n", nil},
		{"INFO {\"auth_required\":true,\"tls_required\":true}\r\n", errNATSListener},
		{"INFO {\"tls_available\":true}\r\n", nil},
	} {
		client, server := net.Pipe()
		go func() { _, _ = io.WriteString(server, test.info) }()
		guard := &guardedNATSConn{Conn: client}
		if _, err := guard.Read(make([]byte, 64)); !errors.Is(err, test.want) {
			t.Errorf("handshake for %q: got %v, want %v", test.info, err, test.want)
		}
		if test.want != nil {
			_ = server.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Errorf("rejected handshake left the socket open: %v", err)
			}
		}
		_ = guard.Close()
		_ = server.Close()
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	_ = client.SetWriteDeadline(time.Now().Add(time.Second))
	guard := &guardedNATSConn{Conn: client, user: "reader", password: "password-fixture"}
	for _, line := range []string{
		"CONNECT {\"user\":\"different\",\"pass\":\"password-fixture\"}\r\n",
		"CONNECT {\"user\":\"reader\",\"pass\":\"different\"}\r\n",
		"CONNECT {\"auth_token\":\"different\"}\r\n",
	} {
		if _, err := guard.Write([]byte(line)); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("handshake allowed an alternate identity: %v", err)
		}
	}
}

func TestNATSTransportRequiresBorrowedConnection(t *testing.T) {
	if c, err := New(Options{Addresses: []string{"nats://broker"}, NATS: &NATSOptions{User: "example", Password: "example-secret"}}); err == nil || !strings.Contains(err.Error(), "Options.Conn") {
		if c != nil {
			c.Stop()
		}
		t.Fatalf("NATS without a borrowed connection must be rejected, got %v", err)
	}
	if c, err := New(Options{Addresses: []string{"http://server"}, Conn: &nats.Conn{}}); err == nil || !strings.Contains(err.Error(), "Options.NATS") {
		if c != nil {
			c.Stop()
		}
		t.Fatalf("Options.Conn without NATS must be rejected, got %v", err)
	}
	if _, err := newNATSTransport(nil, NATSOptions{}); err == nil || !strings.Contains(err.Error(), "Options.Conn") {
		t.Fatalf("nil connection must be rejected, got %v", err)
	}
	if _, err := newNATSTransport(&nats.Conn{}, NATSOptions{Subject: "confhub.client.v2.edge-01"}); err == nil || !strings.Contains(err.Error(), "ConnectNATS") {
		t.Fatalf("a raw NATS connection must not set our cache identity: %v", err)
	}
	conn := startFakeNATS(t, func(fakeNATSRequest) []byte { return nil })
	for _, options := range []Options{
		{NATS: &NATSOptions{User: "different", Password: "example-secret"}, Conn: conn},
		{Addresses: []string{"nats://different:4222"}, NATS: &NATSOptions{}, Conn: conn},
	} {
		if c, err := New(options); err == nil || !strings.Contains(err.Error(), "must match Options.Conn") {
			if c != nil {
				c.Stop()
			}
			t.Fatalf("borrowed connection accepted conflicting identity: %v", err)
		}
	}
	if _, err := newNATSTransport(&nats.Conn{}, NATSOptions{Subject: "custom.get"}); err == nil || !strings.Contains(err.Error(), "confhub.client") {
		t.Fatalf("subject outside confhub.client must be rejected, got %v", err)
	}
	if _, err := newNATSTransport(&nats.Conn{}, NATSOptions{Subject: "confhub.client.*"}); err == nil || !strings.Contains(err.Error(), "subject") {
		t.Fatalf("invalid subject must be rejected before the connection, got %v", err)
	}
}

func TestNATSCacheIsolation(t *testing.T) {
	dir := t.TempDir()
	address := "nats://broker:4222"
	baseline := natsTransport{subject: defaultNATSSubject + ".edge-01", replyPrefix: replyPrefixFor(defaultNATSSubject + ".edge-01"), username: "edge-01"}
	cachePath := func(transport *natsTransport) string {
		t.Helper()
		c := &Client{addresses: []string{address}, tags: "{}", nats: transport}
		if err := c.initCache(dir); err != nil {
			t.Fatal(err)
		}
		return c.cachePath
	}
	original := cachePath(&baseline)
	if cachePath(nil) == original {
		t.Error("NATS and HTTP share a disk cache")
	}
	for _, change := range []func(*natsTransport){
		func(n *natsTransport) { n.subject = defaultNATSSubject + ".edge-02" },
		func(n *natsTransport) { n.username = "edge-02" },
		func(n *natsTransport) { n.username = "" },
		func(n *natsTransport) { n.secure = true },
	} {
		changed := baseline
		change(&changed)
		if cachePath(&changed) == original {
			t.Errorf("changed identity shares original cache: %+v", changed)
		}
	}
	address = "nats://other:4222"
	if cachePath(&baseline) == original {
		t.Error("different broker deployment shares original cache")
	}
	address = "nats://broker:4222"
	copied := baseline
	if cachePath(&copied) != original {
		t.Error("identical authorization context did not reuse cache")
	}
	copied.secure = true
	withoutCert := cachePath(&copied)
	copied.certFingerprint = "cert-a"
	firstCert := cachePath(&copied)
	copied.certFingerprint = "cert-b"
	if firstCert == withoutCert || firstCert == cachePath(&copied) {
		t.Error("TLS client certificate identities share a disk cache")
	}
}

func TestHTTPCacheIsIsolatedByUsername(t *testing.T) {
	dir := t.TempDir()
	path := func(username string) string {
		t.Helper()
		c := &Client{addresses: []string{"https://server"}, tags: "{}"}
		if username != "" {
			c.credentials = &clientCredentials{username: username}
		}
		if err := c.initCache(dir); err != nil {
			t.Fatal(err)
		}
		return c.cachePath
	}
	anonymous, alice, bob := path(""), path("alice"), path("bob")
	if anonymous == alice || anonymous == bob || alice == bob {
		t.Fatal("HTTP cache is shared across accounts")
	}
	if path("alice") != alice {
		t.Fatal("same HTTP account did not reuse its cache")
	}
}

func TestDecodeNATSReply(t *testing.T) {
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	live := Snapshot{Key: key, ID: "config-id", Sequence: 2, Revision: 2, Version: 1, Format: "text", Content: strings.Repeat("\x00", 40000)}
	deleted := Snapshot{Key: key, Sequence: 3, Deleted: true}
	ok := func(snapshot Snapshot) string {
		t.Helper()
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return `{"status":"ok","snapshot":` + string(raw) + `}`
	}
	atLimit := live
	atLimit.Content = ""
	const limit = 1 << 20
	atLimit.Content = strings.Repeat("x", limit-len(ok(atLimit)))
	ceiling := ok(atLimit)
	if len(ceiling) != limit {
		t.Fatalf("reply fixture is %d bytes", len(ceiling))
	}
	wrongKey := live
	wrongKey.Key.Name = "other"
	for _, tc := range []struct {
		name, wire string
		want       Snapshot
		wantErr    error
	}{
		{"single reply", ok(live), live, nil},
		{"tombstone", ok(deleted), deleted, nil},
		{"full reply limit", ceiling, atLimit, nil},
		{"above full reply limit", ceiling + " ", Snapshot{}, ErrTooLarge},
		{"unauthorized", `{"status":"unauthorized"}`, Snapshot{}, ErrUnauthorized},
		{"forbidden", `{"status":"forbidden"}`, Snapshot{}, ErrForbidden},
		{"too large", `{"status":"too_large"}`, Snapshot{}, ErrTooLarge},
		{"bad request", `{"status":"bad_request"}`, Snapshot{}, ErrBadRequest},
		{"unavailable", `{"status":"unavailable"}`, Snapshot{}, ErrUnavailable},
		{"unknown status", `{"status":"other"}`, Snapshot{}, ErrUnavailable},
		{"missing snapshot", `{"status":"ok"}`, Snapshot{}, ErrUnavailable},
		{"null snapshot", `{"status":"ok","snapshot":null}`, Snapshot{}, ErrUnavailable},
		{"wrong key", ok(wrongKey), Snapshot{}, ErrUnavailable},
		{"trailing JSON", ok(deleted) + `{}`, Snapshot{}, ErrUnavailable},
		{"legacy frame", "F\x00\x00\x00\x00" + ok(deleted), Snapshot{}, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeNATSReply(key, []byte(tc.wire), limit)
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Errorf("reply mismatch: error=%v, sequence=%d, content bytes=%d", err, got.Sequence, len(got.Content))
			}
		})
	}
}

func TestDigestReplyDecoding(t *testing.T) {
	names := []string{"one", "two"}
	ok := `{"status":"ok","entries":[{"sequence":7,"revision":2,"id":"a"},{"sequence":8,"revision":3,"id":"b","deleted":true}]}`
	entries, err := decodeDigestReply(names, []byte(ok), 1<<20)
	if err != nil || len(entries) != 2 || entries[0].Sequence != 7 || !entries[1].Deleted || entries[1].ID != "b" {
		t.Fatalf("valid digest: %+v, %v", entries, err)
	}
	for _, tc := range []struct {
		data  string
		limit int64
		want  error
	}{
		{`{"status":"ok","entries":[]}`, 1 << 20, ErrUnavailable},
		{`{"status":"ok","entries":[{"sequence":1,"revision":1,"id":"a"}]}`, 1 << 20, ErrUnavailable},
		{`{"status":"unauthorized"}`, 1 << 20, ErrUnauthorized},
		{`{"status":"forbidden"}`, 1 << 20, ErrForbidden},
		{`{"status":"bad_request"}`, 1 << 20, ErrBadRequest},
		{`{"status":"too_large"}`, 1 << 20, ErrTooLarge},
		{`{"status":"unavailable"}`, 1 << 20, ErrUnavailable},
		{`not json`, 1 << 20, ErrUnavailable},
		{ok, 8, ErrTooLarge},
	} {
		if _, err := decodeDigestReply(names, []byte(tc.data), tc.limit); !errors.Is(err, tc.want) {
			t.Errorf("decodeDigestReply(%s, limit %d) = %v, want %v", tc.data, tc.limit, err, tc.want)
		}
	}
}

func TestDigestStaleness(t *testing.T) {
	client := &Client{records: map[Key]Snapshot{}, ctx: context.Background()}
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "one"}
	if !client.stale(key, digestEntry{}) {
		t.Fatal("an unknown key is always stale")
	}
	client.records[key] = Snapshot{Key: key, Sequence: 3, Revision: 2, ID: "cfg"}
	for _, tc := range []struct {
		entry digestEntry
		want  bool
	}{
		{digestEntry{Sequence: 3, Revision: 2, ID: "cfg"}, false},
		{digestEntry{Sequence: 4, Revision: 2, ID: "cfg"}, true},
		{digestEntry{Sequence: 3, Revision: 3, ID: "cfg"}, true},
		{digestEntry{Sequence: 3, Revision: 2, ID: "other"}, true},
		{digestEntry{Sequence: 3, Revision: 2, ID: "cfg", Deleted: true}, true},
	} {
		if got := client.stale(key, tc.entry); got != tc.want {
			t.Errorf("stale(%+v) = %v, want %v", tc.entry, got, tc.want)
		}
	}
}

var natsReplyNonce = regexp.MustCompile(`^[0-9a-f]{24}$`)

// TestNATSReadsUseGroupSubject checks that namespace and group travel as subject
// tokens and never inside the body: the broker decides from the subject, so the
// body must not be able to override it.
func TestNATSReadsUseGroupSubject(t *testing.T) {
	const prefix = "confhub.client.v2.edge-01"
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	requests := make(chan fakeNATSRequest, 2)
	conn := startFakeNATS(t, func(request fakeNATSRequest) []byte {
		requests <- request
		var body struct {
			Op      string   `json:"op"`
			DataIDs []string `json:"data_ids"`
		}
		_ = json.Unmarshal(request.payload, &body)
		if body.Op == "digest" {
			entries := make([]digestEntry, len(body.DataIDs))
			for i := range entries {
				entries[i] = digestEntry{Sequence: int64(i + 1), Revision: 1, ID: "id"}
			}
			raw, _ := json.Marshal(struct {
				Status  string        `json:"status"`
				Entries []digestEntry `json:"entries"`
			}{"ok", entries})
			return raw
		}
		raw, _ := json.Marshal(struct {
			Status   string   `json:"status"`
			Snapshot Snapshot `json:"snapshot"`
		}{"ok", Snapshot{Key: key, ID: "id", Sequence: 1, Revision: 1, Version: 1, Content: "value", Format: "text"}})
		return raw
	})
	transport, err := newNATSTransport(conn, NATSOptions{Subject: prefix, PollInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if value, err := transport.get(ctx, key, `{"env":"test"}`); err != nil || value.Content != "value" {
		t.Fatalf("get: content=%q error=%v", value.Content, err)
	}
	getBody := assertNATSGroupRequest(t, prefix, <-requests, key)
	if len(getBody) != 3 {
		t.Errorf("get body has %d fields: %v", len(getBody), getBody)
	}
	var op, dataID string
	var tags map[string]string
	if json.Unmarshal(getBody["op"], &op) != nil || op != "get" {
		t.Errorf("get op = %q", op)
	}
	if json.Unmarshal(getBody["data_id"], &dataID) != nil || dataID != key.Name {
		t.Errorf("get data_id = %q, want %q", dataID, key.Name)
	}
	if json.Unmarshal(getBody["tags"], &tags) != nil || tags["env"] != "test" {
		t.Errorf("get tags = %v", tags)
	}

	names := []string{"one", "two"}
	entries, err := transport.digest(ctx, key.Namespace, key.Group, names, `{"env":"test"}`)
	if err != nil || len(entries) != len(names) {
		t.Fatalf("digest: entries=%+v error=%v", entries, err)
	}
	digestBody := assertNATSGroupRequest(t, prefix, <-requests, key)
	if len(digestBody) != 3 {
		t.Errorf("digest body has %d fields: %v", len(digestBody), digestBody)
	}
	var gotNames []string
	tags = nil
	if json.Unmarshal(digestBody["op"], &op) != nil || op != "digest" {
		t.Errorf("digest op = %q", op)
	}
	if json.Unmarshal(digestBody["data_ids"], &gotNames) != nil || strings.Join(gotNames, ",") != strings.Join(names, ",") {
		t.Errorf("digest data_ids = %v, want %v", gotNames, names)
	}
	if json.Unmarshal(digestBody["tags"], &tags) != nil || tags["env"] != "test" {
		t.Errorf("digest tags = %v", tags)
	}
}

// A namespace or group that cannot be one subject token must be refused before
// anything is published, otherwise a wildcard could steer the broker's ACL.
func TestNATSInvalidGroupIsRejectedBeforePublish(t *testing.T) {
	const prefix = "confhub.client.v2.edge-01"
	requests := make(chan fakeNATSRequest, 1)
	conn := startFakeNATS(t, func(request fakeNATSRequest) []byte {
		requests <- request
		return []byte(`{"status":"ok"}`)
	})
	transport, err := newNATSTransport(conn, NATSOptions{Subject: prefix, PollInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, key := range []Key{
		{Namespace: "", Group: "DEFAULT_GROUP", Name: "config"},
		{Namespace: "public.*", Group: "DEFAULT_GROUP", Name: "config"},
		{Namespace: "public", Group: "DEFAULT GROUP", Name: "config"},
		{Namespace: "public", Group: "a.b", Name: "config"},
		{Namespace: "public", Group: strings.Repeat("a", 65), Name: "config"},
	} {
		if _, err := transport.get(ctx, key, `{}`); !errors.Is(err, ErrBadRequest) {
			t.Errorf("get %v: %v, want ErrBadRequest", key, err)
		}
		if _, err := transport.digest(ctx, key.Namespace, key.Group, []string{key.Name}, `{}`); !errors.Is(err, ErrBadRequest) {
			t.Errorf("digest %v: %v, want ErrBadRequest", key, err)
		}
	}
	select {
	case request := <-requests:
		t.Fatalf("invalid key reached the broker on %q", request.subject)
	case <-time.After(50 * time.Millisecond):
	}
}

func assertNATSGroupRequest(t *testing.T, prefix string, request fakeNATSRequest, key Key) map[string]json.RawMessage {
	t.Helper()
	wantSubject := prefix + ".read." + key.Namespace + "." + key.Group
	if request.subject != wantSubject {
		t.Errorf("request subject = %q, want %q", request.subject, wantSubject)
	}
	wantReply := "confhub.reply" + strings.TrimPrefix(prefix, "confhub.client") + ".read." + key.Namespace + "." + key.Group + "."
	nonce, ok := strings.CutPrefix(request.reply, wantReply)
	if !ok || !natsReplyNonce.MatchString(nonce) {
		t.Errorf("reply subject = %q, want a nonce under %q", request.reply, wantReply)
	}
	return decodeNATSBody(t, request.payload)
}

func decodeNATSBody(t *testing.T, payload []byte) map[string]json.RawMessage {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("decode request body %q: %v", payload, err)
	}
	if _, ok := body["namespace"]; ok {
		t.Errorf("request body carries namespace: %s", payload)
	}
	if _, ok := body["group"]; ok {
		t.Errorf("request body carries group: %s", payload)
	}
	return body
}

type fakeNATSRequest struct {
	subject string
	reply   string
	payload []byte
}

const fakeNATSInfo = "INFO {\"server_id\":\"fake\",\"server_name\":\"fake\",\"version\":\"2.10.0\",\"proto\":1,\"auth_required\":true,\"host\":\"127.0.0.1\",\"port\":4222,\"headers\":false,\"max_payload\":1048576}\r\n"

// startFakeNATS runs just enough of the NATS wire protocol to capture the
// subject and body of one or more requests and answer on their reply subject.
func startFakeNATS(t *testing.T, respond func(fakeNATSRequest) []byte) *nats.Conn {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		server, err := listener.Accept()
		if err != nil {
			return
		}
		serveFakeNATS(server, respond)
	}()
	conn, err := ConnectNATS(context.Background(), []string{"nats://" + listener.Addr().String()}, time.Second, NATSOptions{User: "example", Password: "example-secret"})
	if err != nil {
		t.Fatalf("connect fake NATS: %v", err)
	}
	t.Cleanup(func() {
		conn.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	})
	return conn
}

func serveFakeNATS(conn net.Conn, respond func(fakeNATSRequest) []byte) {
	defer conn.Close()
	if _, err := io.WriteString(conn, fakeNATSInfo); err != nil {
		return
	}
	reader := bufio.NewReader(conn)
	subscriptions := map[string]string{}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(strings.TrimRight(line, "\r\n"))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "PING":
			if _, err := io.WriteString(conn, "PONG\r\n"); err != nil {
				return
			}
		case "SUB":
			if len(fields) != 3 {
				return
			}
			subscriptions[fields[1]] = fields[2]
		case "UNSUB":
			if len(fields) >= 2 {
				for subject, sid := range subscriptions {
					if sid == fields[1] {
						delete(subscriptions, subject)
					}
				}
			}
		case "PUB":
			if len(fields) != 3 && len(fields) != 4 {
				return
			}
			reply := ""
			if len(fields) == 4 {
				reply = fields[2]
			}
			size, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || size < 0 {
				return
			}
			payload := make([]byte, size)
			if _, err := io.ReadFull(reader, payload); err != nil {
				return
			}
			var crlf [2]byte
			if _, err := io.ReadFull(reader, crlf[:]); err != nil {
				return
			}
			request := fakeNATSRequest{subject: fields[1], reply: reply, payload: payload}
			if reply == "" {
				continue
			}
			response := respond(request)
			sid, ok := subscriptions[reply]
			if response == nil || !ok {
				continue
			}
			if _, err := fmt.Fprintf(conn, "MSG %s %s %d\r\n", reply, sid, len(response)); err != nil {
				return
			}
			if _, err := conn.Write(response); err != nil {
				return
			}
			if _, err := io.WriteString(conn, "\r\n"); err != nil {
				return
			}
		}
	}
}

// A watched key must be refreshed through a digest request. The client context
// has no deadline, and nats.go refuses to flush such a context, so a poll has to
// bound itself; without that, a watcher would only ever see its baseline.
func TestWatchRefreshesThroughDigest(t *testing.T) {
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	var mu sync.Mutex
	gets := 0
	conn := startFakeNATS(t, func(request fakeNATSRequest) []byte {
		var body struct {
			Op string `json:"op"`
		}
		_ = json.Unmarshal(request.payload, &body)
		if body.Op == "digest" {
			raw, _ := json.Marshal(struct {
				Status  string        `json:"status"`
				Entries []digestEntry `json:"entries"`
			}{"ok", []digestEntry{{Sequence: 2, Revision: 2, ID: "id-2"}}})
			return raw
		}
		mu.Lock()
		gets++
		revision := gets
		mu.Unlock()
		content := "first"
		if revision > 1 {
			content = "second"
		}
		raw, _ := json.Marshal(struct {
			Status   string   `json:"status"`
			Snapshot Snapshot `json:"snapshot"`
		}{"ok", Snapshot{Key: key, ID: "id", Sequence: int64(revision), Revision: int64(revision), Version: 1, Content: content, Format: "text"}})
		return raw
	})
	client, err := New(Options{
		NATS: &NATSOptions{Subject: "confhub.client.v2.test", PollInterval: 100 * time.Millisecond},
		Conn: conn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	changes := make(chan string, 4)
	if err := client.Subscribe(ctx, key, func(_ context.Context, value Snapshot) {
		changes <- value.Content
	}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case content := <-changes:
			if content == "second" {
				return
			}
		case <-ctx.Done():
			t.Fatal("watcher never refreshed through a digest poll")
		}
	}
}
