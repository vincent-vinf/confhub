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

// Run against a dedicated verified mTLS broker with max_payload >= 1 MiB.
func TestNATSBrokerIntegration(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_URL and CONFHUB_TEST_GO_SDK_NATS_{CA,CERT,KEY} for a dedicated mTLS broker")
	}
	options := brokerIntegrationNATSOptions()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	responder, err := connectNATS(ctx, []string{address}, time.Second, options)
	if err != nil {
		t.Fatal(err)
	}
	defer responder.conn.Close()
	if !responder.conn.IsConnected() {
		t.Fatalf("test responder failed to connect: %v", responder.conn.LastError())
	}
	if limit := responder.conn.MaxPayload(); limit <= maxNATSReplyBytes {
		t.Fatalf("broker max_payload=%d; need to be able to send a %d byte reply to test rejection", limit, maxNATSReplyBytes+1)
	}
	clientOptions := Options{Addresses: []string{address}, Tags: map[string]string{"env": "test"}, NATS: &options, CacheDir: t.TempDir()}
	newClient := func() *Client {
		t.Helper()
		c, err := New(clientOptions)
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
	subject := options.Subject + "." + options.App
	inboxPrefix := "_INBOX.confhub." + options.App + "."
	var requests atomic.Int64
	requestSeen := make(chan struct{}, 1)
	requestSub, err := responder.conn.Subscribe(subject, func(msg *nats.Msg) {
		requests.Add(1)
		select {
		case requestSeen <- struct{}{}:
		default:
		}
		suffix, appInbox := strings.CutPrefix(msg.Reply, inboxPrefix)
		connToken, requestToken, nativeInbox := strings.Cut(suffix, ".")
		var fields map[string]json.RawMessage
		var gotKey Key
		var tags map[string]string
		if err := json.Unmarshal(msg.Data, &fields); err != nil || len(fields) != 2 ||
			json.Unmarshal(fields["key"], &gotKey) != nil || gotKey != key ||
			json.Unmarshal(fields["tags"], &tags) != nil || tags["env"] != "test" ||
			msg.Subject != subject || !appInbox || !nativeInbox || connToken == "" || requestToken == "" || strings.Contains(requestToken, ".") {
			t.Error("expected a native request to the configured app subject with only key and tags and an app-scoped reply inbox")
		}
		if err := msg.Respond(*reply.Load()); err != nil {
			t.Errorf("publish one native JSON response: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := responder.conn.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	if value, err := c.Get(ctx, key); err != nil || value.Content != content || value.Source != Online {
		t.Fatalf("large Get: content size %d, source %q, error %v", len(value.Content), value.Source, err)
	}
	if count := requests.Load(); count != 1 {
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

	// Pad with configuration text so both replies are otherwise-valid JSON
	// envelopes, and the oversized one would replace the cached revision.
	exact := snapshot(2, "")
	exact.Content = strings.Repeat("x", maxNATSReplyBytes-len(envelope("ok", &exact)))
	setReply(envelope("ok", &exact))
	if value, err := c.Get(ctx, key); err != nil || value.Content != exact.Content || value.Source != Online {
		t.Fatalf("Get at reply ceiling: content size %d, source %q, error %v", len(value.Content), value.Source, err)
	}
	oversized := snapshot(3, exact.Content+"x")
	setReply(envelope("ok", &oversized))
	if value, err := c.Get(ctx, key); !errors.Is(err, ErrTooLarge) || value != (Snapshot{}) {
		t.Fatalf("oversized reply accepted: sequence %d, source %q, error %v", value.Sequence, value.Source, err)
	}

	// SDK tag validation limits ordinary payloads below the wire ceiling.
	// Exercise the transport directly with an otherwise valid JSON object.
	tags := brokerIntegrationTags(t, key, maxNATSRequestBytes)
	setReply(envelope("ok", &first))
	if value, err := c.nats.get(ctx, key, tags); err != nil || value.Sequence != 1 {
		t.Fatalf("Get at request ceiling: sequence %d, error %v", value.Sequence, err)
	}
	before := requests.Load()
	select {
	case <-requestSeen:
	default:
	}
	tooBig := brokerIntegrationTags(t, key, maxNATSRequestBytes+1)
	if _, err := c.nats.get(ctx, key, tooBig); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Get above request ceiling: %v; want ErrTooLarge", err)
	}
	select {
	case <-requestSeen:
		t.Fatalf("oversized request reached the broker (request count %d -> %d)", before, requests.Load())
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
	if err := responder.conn.FlushWithContext(ctx); err != nil {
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
		transport, err := connectNATS(ctx, []string{address}, time.Second, options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(transport.conn.Close)
		if !transport.conn.IsConnected() {
			t.Fatalf("test connection failed: %v", transport.conn.LastError())
		}
		return transport
	}
	responder, client := connect(), connect()
	limit := int(client.conn.MaxPayload())
	if limit < 1024 || limit >= maxNATSRequestBytes {
		t.Fatalf("broker max_payload=%d; need 1024 <= max_payload < %d", limit, maxNATSRequestBytes)
	}
	var requests atomic.Int64
	_, err := responder.conn.Subscribe(options.Subject+"."+options.App, func(msg *nats.Msg) {
		requests.Add(1)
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
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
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
		App: "sdk-integration", Subject: "confhub.test." + strings.TrimPrefix(nats.NewInbox(), "_INBOX."), PollInterval: 100 * time.Millisecond,
	}
}

func brokerIntegrationTags(t *testing.T, key Key, requestBytes int) string {
	t.Helper()
	const tags = `{"env":"test","padding":""}`
	raw, err := json.Marshal(struct {
		Key  Key             `json:"key"`
		Tags json.RawMessage `json:"tags"`
	}{key, json.RawMessage(tags)})
	if err != nil {
		t.Fatal(err)
	}
	return tags[:len(tags)-2] + strings.Repeat("x", requestBytes-len(raw)) + tags[len(tags)-2:]
}
