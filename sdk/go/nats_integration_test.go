package confhub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Run against a dedicated verified mTLS broker with a negotiated max_payload.
func TestNATSBrokerIntegration(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_URL and CONFHUB_TEST_GO_SDK_NATS_{CA,CERT,KEY} for a dedicated mTLS broker")
	}
	options := brokerIntegrationNATSOptions()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// The SDK never dials: the test owns every connection and shares it.
	connect := func() *nats.Conn {
		t.Helper()
		conn, err := ConnectNATS(ctx, []string{address}, time.Second, options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		if !conn.IsConnected() {
			t.Fatalf("test connection failed to connect: %v", conn.LastError())
		}
		return conn
	}
	responder := connect()
	limit := responder.MaxPayload()
	if limit < 64<<10 {
		t.Fatalf("broker max_payload=%d; need at least 64 KiB for the full-reply check", limit)
	}
	clientOptions := Options{Addresses: []string{address}, Tags: map[string]string{"env": "test"}, NATS: &options, CacheDir: t.TempDir()}
	newClient := func() *Client {
		t.Helper()
		options := clientOptions
		options.Conn = connect()
		c, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			closeCtx, finish := context.WithTimeout(context.Background(), time.Second)
			defer finish()
			if err := c.Close(closeCtx); err != nil {
				t.Error(err)
			}
		})
		return c
	}
	c := newClient()
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	if _, err := c.Get(ctx, key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no responders: %v", err)
	}

	envelope := func(status string, snapshot *Snapshot) []byte {
		t.Helper()
		raw, err := json.Marshal(struct {
			Status   string    `json:"status"`
			Snapshot *Snapshot `json:"snapshot,omitempty"`
		}{status, snapshot})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	content := strings.Repeat("sample", 40000)
	snapshot := func(seq int64, value string) Snapshot {
		return Snapshot{Key: key, ID: "id", Sequence: seq, Revision: seq, Version: seq, Content: value, Format: "text"}
	}
	var reply atomic.Pointer[[]byte]
	setReply := func(raw []byte) { reply.Store(&raw) }
	first := snapshot(1, content)
	setReply(envelope("ok", &first))
	subject := options.Subject
	var gets atomic.Int64
	getSeen := make(chan struct{}, 1)
	// Every read, digest or content, travels on the group subject and is
	// answered on the confhub.reply subject of the same group.
	requestSub, err := responder.Subscribe(subject+".read.*.*", func(msg *nats.Msg) {
		namespace, group, ok := natsGroupFromSubject(subject, msg.Subject)
		if !ok || namespace != key.Namespace || group != key.Group {
			t.Errorf("request subject %q does not name %s/%s", msg.Subject, key.Namespace, key.Group)
			return
		}
		replyPrefix := replyPrefixFor(subject) + ".read." + namespace + "." + group + "."
		nonce, ok := strings.CutPrefix(msg.Reply, replyPrefix)
		if !ok || len(nonce) != 24 {
			t.Errorf("reply subject %q is not a nonce under %q", msg.Reply, replyPrefix)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(msg.Data, &fields); err != nil || fields["namespace"] != nil || fields["group"] != nil {
			t.Errorf("request body must not carry namespace or group: %s", msg.Data)
			return
		}
		var op string
		_ = json.Unmarshal(fields["op"], &op)
		var tags map[string]string
		if json.Unmarshal(fields["tags"], &tags) != nil || tags["env"] != "test" {
			t.Errorf("request tags = %v", tags)
		}
		switch op {
		case "get":
			gets.Add(1)
			select {
			case getSeen <- struct{}{}:
			default:
			}
			if len(fields) != 3 {
				t.Errorf("get body fields = %v", fields)
			}
			var name string
			if json.Unmarshal(fields["data_id"], &name) != nil || name != key.Name {
				t.Errorf("get data_id = %q, want %q", name, key.Name)
			}
			if err := msg.Respond(*reply.Load()); err != nil {
				t.Errorf("publish one native JSON response: %v", err)
			}
		case "digest":
			if len(fields) != 3 {
				t.Errorf("digest body fields = %v", fields)
			}
			var names []string
			if err := json.Unmarshal(fields["data_ids"], &names); err != nil {
				t.Errorf("decode digest data_ids: %v", err)
				return
			}
			// Derive the digest from the same current answer a get would see,
			// so watch tests can drive both operations with setReply.
			var current struct {
				Status   string    `json:"status"`
				Snapshot *Snapshot `json:"snapshot"`
			}
			_ = json.Unmarshal(*reply.Load(), &current)
			var entries []digestEntry
			if current.Status == "ok" && current.Snapshot != nil {
				for range names {
					entries = append(entries, digestEntry{Sequence: current.Snapshot.Sequence, Revision: current.Snapshot.Revision, ID: current.Snapshot.ID, Deleted: current.Snapshot.Deleted})
				}
			}
			raw, err := json.Marshal(struct {
				Status  string        `json:"status"`
				Entries []digestEntry `json:"entries"`
			}{
				current.Status, entries,
			})
			if err != nil {
				t.Errorf("encode digest reply: %v", err)
				return
			}
			if err := msg.Respond(raw); err != nil {
				t.Errorf("publish digest response: %v", err)
			}
		default:
			t.Errorf("unexpected request op %q", op)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := responder.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	if value, err := c.Get(ctx, key); err != nil || value.Content != content || value.Source != Online {
		t.Fatalf("large Get: content size %d, source %q, error %v", len(value.Content), value.Source, err)
	}
	if count := gets.Load(); count != 1 {
		t.Fatalf("Get used %d native requests, want 1", count)
	}

	// An unavailable response may use either cache tier; explicit denials
	// must not expose the fresh client’s persisted copy or this client’s copy.
	fromDisk := newClient()
	for _, tc := range []struct {
		status string
		err    error
	}{
		{"unauthorized", ErrUnauthorized},
		{"forbidden", ErrForbidden},
		{"too_large", ErrTooLarge},
		{"bad_request", ErrBadRequest},
	} {
		setReply(envelope(tc.status, nil))
		for _, client := range []*Client{c, fromDisk} {
			if value, err := client.Get(ctx, key); !errors.Is(err, tc.err) || value != (Snapshot{}) {
				t.Fatalf("%s: got snapshot=%t, error %v; want error without cached data", tc.status, value != (Snapshot{}), err)
			}
		}
	}
	setReply(envelope("unavailable", nil))
	for _, tc := range []struct {
		client *Client
		source Source
	}{{c, Memory}, {fromDisk, Disk}} {
		if value, err := tc.client.Get(ctx, key); err != nil || value.Source != tc.source || value.Content != content {
			t.Fatalf("unavailable: got source %q, error %v; want cached %q", value.Source, err, tc.source)
		}
	}
	// A cancelled call must surface cancellation, not a cached snapshot.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if value, err := c.Get(cancelled, key); !errors.Is(err, context.Canceled) || value != (Snapshot{}) {
		t.Fatalf("cancelled Get: snapshot=%t, error %v; want context.Canceled", value != (Snapshot{}), err)
	}

	// The broker's max_payload is the only reply ceiling: a reply at that
	// limit must arrive intact. Larger replies are rejected by the broker or
	// by the responder before they reach the client.
	exact := snapshot(2, "")
	exact.Content = strings.Repeat("x", int(limit)-len(envelope("ok", &exact)))
	setReply(envelope("ok", &exact))
	if value, err := c.Get(ctx, key); err != nil || value.Content != exact.Content || value.Source != Online {
		t.Fatalf("Get at reply ceiling: content size %d, source %q, error %v", len(value.Content), value.Source, err)
	}

	// SDK tag validation limits ordinary payloads below the wire ceiling.
	// Exercise the transport directly with an otherwise valid JSON object.
	tags := brokerIntegrationTags(t, key, maxNATSRequestBytes)
	setReply(envelope("ok", &first))
	if value, err := c.nats.get(ctx, key, tags); err != nil || value.Sequence != 1 {
		t.Fatalf("Get at request ceiling: sequence %d, error %v", value.Sequence, err)
	}
	before := gets.Load()
	select {
	case <-getSeen:
	default:
	}
	tooBig := brokerIntegrationTags(t, key, maxNATSRequestBytes+1)
	if _, err := c.nats.get(ctx, key, tooBig); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Get above request ceiling: %v; want ErrTooLarge", err)
	}
	select {
	case <-getSeen:
		t.Fatalf("oversized request reached the broker (request count %d -> %d)", before, gets.Load())
	case <-time.After(50 * time.Millisecond):
	}

	setReply(envelope("ok", &exact))
	updates := make(chan Snapshot, 8)
	if _, err := c.SubscribeWithOptions(ctx, key, SubscribeOptions{SkipInitial: true}, func(ctx context.Context, value Snapshot) {
		select {
		case updates <- value:
		case <-ctx.Done():
		}
	}); err != nil {
		t.Fatal(err)
	}
	assertUpdate := func(seq int64, deleted bool) {
		t.Helper()
		select {
		case value := <-updates:
			if value.Sequence != seq || value.Deleted != deleted || value.Source != Online {
				t.Fatalf("got sequence %d, deleted=%t, source=%q; want sequence %d, deleted=%t, online", value.Sequence, value.Deleted, value.Source, seq, deleted)
			}
		case <-ctx.Done():
			t.Fatalf("missing notification for sequence %d", seq)
		}
	}
	setReply(envelope("too_large", nil))
	select {
	case err := <-c.Errors():
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("watch reported %v; want ErrTooLarge", err)
		}
	case value := <-updates:
		t.Fatalf("rejected watch poll delivered sequence %d, deleted=%v", value.Sequence, value.Deleted)
	case <-ctx.Done():
		t.Fatal("watch did not report rejected poll")
	}
	select {
	case value := <-updates:
		t.Fatalf("rejected watch poll delivered sequence %d, deleted=%v", value.Sequence, value.Deleted)
	default:
	}
	third := snapshot(3, content)
	setReply(envelope("ok", &third))
	assertUpdate(3, false)
	setReply(envelope("ok", &first))
	if value, err := c.Get(ctx, key); err != nil || value.Sequence != 3 {
		t.Fatalf("stale read: got sequence %d; error %v", value.Sequence, err)
	}
	tombstone := Snapshot{Key: key, Sequence: 4, Deleted: true}
	setReply(envelope("ok", &tombstone))
	assertUpdate(4, true)
	if value, err := c.Get(ctx, key); !errors.Is(err, ErrNotFound) || !value.Deleted {
		t.Fatalf("tombstone: deleted=%v, error=%v", value.Deleted, err)
	}
	if err := requestSub.Unsubscribe(); err != nil {
		t.Fatal(err)
	}
	if err := responder.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	if value, err := c.Get(ctx, key); !errors.Is(err, ErrNotFound) || !value.Deleted {
		t.Fatalf("cached tombstone with no responder: deleted=%v, error=%v", value.Deleted, err)
	}
	if value, err := newClient().Get(ctx, key); !errors.Is(err, ErrUnavailable) || value != (Snapshot{}) {
		t.Fatalf("tombstone should evict disk cache: source=%q, error=%v", value.Source, err)
	}
}

// Reuse the CA and client certificate against another verified mTLS broker,
// but configure max_payload below 256 KiB (e.g. 4 KiB).
func TestNATSBrokerSmallPayloadIntegration(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_SMALL_PAYLOAD_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_SMALL_PAYLOAD_URL for a dedicated mTLS broker with a small max_payload")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	options := brokerIntegrationNATSOptions()
	connect := func() *natsTransport {
		t.Helper()
		conn, err := ConnectNATS(ctx, []string{address}, time.Second, options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		if !conn.IsConnected() {
			t.Fatalf("test connection failed: %v", conn.LastError())
		}
		transport, err := newNATSTransport(conn, options)
		if err != nil {
			t.Fatal(err)
		}
		return transport
	}
	responder, client := connect(), connect()
	limit := int(client.conn.MaxPayload())
	if limit < 1024 || limit >= maxNATSRequestBytes {
		t.Fatalf("broker max_payload=%d; need 1024 <= max_payload < %d", limit, maxNATSRequestBytes)
	}
	var requests atomic.Int64
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	_, err := responder.conn.Subscribe(options.Subject+".read.*.*", func(msg *nats.Msg) {
		requests.Add(1)
		namespace, group, ok := natsGroupFromSubject(options.Subject, msg.Subject)
		if !ok || namespace != key.Namespace || group != key.Group {
			t.Errorf("request subject %q does not name %s/%s", msg.Subject, key.Namespace, key.Group)
		}
		if len(msg.Data) != limit {
			t.Errorf("broker received %d-byte request; want %d bytes", len(msg.Data), limit)
		}
		if err := msg.Respond([]byte(`{"status":"forbidden"}`)); err != nil {
			t.Errorf("publish response: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := responder.conn.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.get(ctx, key, brokerIntegrationTags(t, key, limit)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("request at broker ceiling: %v; want responder's ErrForbidden", err)
	}
	if _, err := client.get(ctx, key, brokerIntegrationTags(t, key, limit+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("request above broker ceiling: %v; want ErrTooLarge", err)
	}
	if count := requests.Load(); count != 1 {
		t.Fatalf("broker delivered %d requests, want 1", count)
	}
}

func brokerIntegrationNATSOptions() NATSOptions {
	return NATSOptions{
		CAFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_CA"), CertFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_CERT"), KeyFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_KEY"),
		Subject: "confhub.client.v2.test." + strings.TrimPrefix(nats.NewInbox(), "_INBOX."), PollInterval: 100 * time.Millisecond,
	}
}

// natsGroupFromSubject reads the namespace and group the broker sees, never the
// body, so a responder enforces the same subject policy as production.
func natsGroupFromSubject(prefix, subject string) (namespace, group string, ok bool) {
	rest, found := strings.CutPrefix(subject, prefix+".read.")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func brokerIntegrationTags(t *testing.T, key Key, requestBytes int) string {
	t.Helper()
	const tags = `{"env":"test","padding":""}`
	raw, err := json.Marshal(struct {
		Op     string          `json:"op"`
		DataID string          `json:"data_id"`
		Tags   json.RawMessage `json:"tags"`
	}{"get", key.Name, json.RawMessage(tags)})
	if err != nil {
		t.Fatal(err)
	}
	return tags[:len(tags)-2] + strings.Repeat("x", requestBytes-len(raw)) + tags[len(tags)-2:]
}

// One connection per process: every client borrows it, and closing a client
// must leave the connection usable for the rest of the process.
func TestNATSBorrowedConnectionIsSharedAndOutlivesClients(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_URL and CONFHUB_TEST_GO_SDK_NATS_{CA,CERT,KEY} for a dedicated mTLS broker")
	}
	options := brokerIntegrationNATSOptions()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := ConnectNATS(ctx, []string{address}, time.Second, options)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got, want := conn.Opts.Name, "confhub"; got != want {
		t.Fatalf("connection name = %q, want %q", got, want)
	}

	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "shared"}
	if _, err := conn.Subscribe(options.Subject+".read.*.*", func(msg *nats.Msg) {
		namespace, group, ok := natsGroupFromSubject(options.Subject, msg.Subject)
		if !ok || namespace != key.Namespace || group != key.Group {
			t.Errorf("request subject %q does not name %s/%s", msg.Subject, key.Namespace, key.Group)
		}
		wantReply := replyPrefixFor(options.Subject) + ".read." + namespace + "." + group + "."
		if _, ok := strings.CutPrefix(msg.Reply, wantReply); !ok {
			t.Errorf("reply subject %q is outside %q", msg.Reply, wantReply)
		}
		snapshot := Snapshot{Key: key, ID: "id", Sequence: 1, Revision: 1, Version: 1, Content: "shared", Format: "text"}
		raw, err := json.Marshal(struct {
			Status   string    `json:"status"`
			Snapshot *Snapshot `json:"snapshot,omitempty"`
		}{"ok", &snapshot})
		if err != nil {
			t.Errorf("marshal reply: %v", err)
			return
		}
		if err := msg.Respond(raw); err != nil {
			t.Errorf("publish response: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := conn.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		client, err := New(Options{Addresses: []string{address}, NATS: &options, Conn: conn})
		if err != nil {
			t.Fatal(err)
		}
		value, err := client.Get(ctx, key)
		if err != nil || value.Content != "shared" {
			t.Fatalf("client %d: value=%q error=%v", i, value.Content, err)
		}
		closeCtx, finish := context.WithTimeout(context.Background(), 2*time.Second)
		err = client.Close(closeCtx)
		finish()
		if err != nil {
			t.Fatalf("client %d close: %v", i, err)
		}
		if conn.IsClosed() {
			t.Fatalf("closing client %d closed the borrowed connection", i)
		}
	}

	// The connection still serves the process after every client shut down.
	value, err := newBorrowedTransport(t, conn, options).get(ctx, key, `{}`)
	if err != nil || value.Content != "shared" {
		t.Fatalf("borrowed connection unusable after clients closed: value=%q error=%v", value.Content, err)
	}
}

func newBorrowedTransport(t *testing.T, conn *nats.Conn, options NATSOptions) *natsTransport {
	t.Helper()
	transport, err := newNATSTransport(conn, options)
	if err != nil {
		t.Fatal(err)
	}
	return transport
}

// Polling must ask for revisions, not for the configuration, and must read the
// content again only when the revision it sees differs from the cached one.
func TestNATSDigestPollingTransfersOnlyRevisions(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_URL and CONFHUB_TEST_GO_SDK_NATS_{CA,CERT,KEY} for a dedicated mTLS broker")
	}
	options := brokerIntegrationNATSOptions()
	options.PollInterval = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := ConnectNATS(ctx, []string{address}, time.Second, options)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "digest"}
	var revision atomic.Int64
	revision.Store(1)
	envelope := func(status string, snapshot *Snapshot) []byte {
		t.Helper()
		raw, err := json.Marshal(struct {
			Status   string    `json:"status"`
			Snapshot *Snapshot `json:"snapshot,omitempty"`
		}{status, snapshot})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var gets, digests atomic.Int64
	if _, err := conn.Subscribe(options.Subject+".read.*.*", func(msg *nats.Msg) {
		namespace, group, ok := natsGroupFromSubject(options.Subject, msg.Subject)
		if !ok || namespace != key.Namespace || group != key.Group {
			t.Errorf("request subject %q does not name %s/%s", msg.Subject, key.Namespace, key.Group)
		}
		var request struct {
			Op      string   `json:"op"`
			DataID  string   `json:"data_id"`
			DataIDs []string `json:"data_ids"`
		}
		if err := json.Unmarshal(msg.Data, &request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		switch request.Op {
		case "get":
			gets.Add(1)
			seq := revision.Load()
			if err := msg.Respond(envelope("ok", &Snapshot{Key: key, ID: "cfg", Sequence: seq, Revision: seq, Version: seq, Content: "value", Format: "text"})); err != nil {
				t.Errorf("publish snapshot: %v", err)
			}
		case "digest":
			digests.Add(1)
			entries := make([]digestEntry, 0, len(request.DataIDs))
			seq := revision.Load()
			for range request.DataIDs {
				entries = append(entries, digestEntry{Sequence: seq, Revision: seq, ID: "cfg"})
			}
			raw, err := json.Marshal(struct {
				Status  string        `json:"status"`
				Entries []digestEntry `json:"entries"`
			}{"ok", entries})
			if err != nil {
				t.Errorf("encode digest reply: %v", err)
				return
			}
			if err := msg.Respond(raw); err != nil {
				t.Errorf("publish digest: %v", err)
			}
		default:
			t.Errorf("unexpected request op %q", request.Op)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := conn.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}

	client, err := New(Options{Addresses: []string{address}, NATS: &options, Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeCtx, finish := context.WithTimeout(context.Background(), 2*time.Second)
		defer finish()
		_ = client.Close(closeCtx)
	}()
	changes := make(chan int64, 4)
	if _, err := client.SubscribeWithOptions(ctx, key, SubscribeOptions{SkipInitial: true}, func(_ context.Context, value Snapshot) {
		select {
		case changes <- value.Revision:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if got := gets.Load(); got != 1 {
		t.Fatalf("unchanged key was re-read %d times; want only the initial read", got)
	}
	if digests.Load() < 2 {
		t.Fatalf("digest polls = %d; want the client to keep polling", digests.Load())
	}
	revision.Store(2)
	select {
	case got := <-changes:
		if got != 2 {
			t.Fatalf("callback revision = %d, want 2", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("digest change did not reach the callback")
	}
	if gets.Load() < 2 {
		t.Fatal("changed key was not read again")
	}
}
