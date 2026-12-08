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

// Run against a dedicated verified mTLS broker (max_payload=32KB is enough).
func TestNATSBrokerIntegration(t *testing.T) {
	address := os.Getenv("CONFHUB_TEST_GO_SDK_NATS_URL")
	if address == "" {
		t.Skip("set CONFHUB_TEST_GO_SDK_NATS_URL and CONFHUB_TEST_GO_SDK_NATS_{CA,CERT,KEY} for a dedicated mTLS broker")
	}
	options := NATSOptions{
		CAFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_CA"), CertFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_CERT"), KeyFile: os.Getenv("CONFHUB_TEST_GO_SDK_NATS_KEY"),
		InboxPrefix: "_INBOX.sdk-integration", Subject: "confhub.test." + strings.TrimPrefix(nats.NewInbox(), "_INBOX."), PollInterval: 100 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	responder, err := connectNATS(ctx, []string{address}, time.Second, options)
	if err != nil {
		t.Fatal(err)
	}
	defer responder.conn.Close()
	if !responder.conn.IsConnected() {
		t.Fatalf("test responder failed to connect: %v", responder.conn.LastError())
	}
	c, err := New(Options{Addresses: []string{address}, Tags: map[string]string{"env": "test"}, NATS: &options})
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
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	if _, err := c.Get(ctx, key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no responders: %v", err)
	}
	content := strings.Repeat("sample", 40000)
	var revision atomic.Int64
	revision.Store(1)
	requests := make(chan string, 64)
	_, err = responder.conn.Subscribe(options.Subject+".sdk-integration", func(msg *nats.Msg) {
		var request struct {
			Key  Key               `json:"key"`
			Tags map[string]string `json:"tags"`
		}
		if json.Unmarshal(msg.Data, &request) != nil || request.Key != key || request.Tags["env"] != "test" || !strings.HasPrefix(msg.Reply, options.InboxPrefix+".") {
			_ = msg.Respond([]byte("E"))
			return
		}
		select {
		case requests <- msg.Reply:
		default:
		}
		seq := revision.Load()
		snapshot := Snapshot{Key: key, ID: "id", Sequence: seq, Revision: seq, Version: seq, Content: content, Format: "text"}
		if seq == 3 {
			snapshot = Snapshot{Key: key, Sequence: seq, Deleted: true}
		}
		raw, _ := json.Marshal(snapshot)
		chunkSize := int(min(responder.conn.MaxPayload(), maxNATSChunkBytes)) - 5
		offset := 0
		for len(raw) > chunkSize {
			if msg.Respond(testNATSFrame('C', offset, raw[:chunkSize])) != nil {
				return
			}
			raw = raw[chunkSize:]
			offset += chunkSize
		}
		_ = msg.Respond(testNATSFrame('F', offset, raw))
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
	updates := make(chan Snapshot, 8)
	if _, err := c.SubscribeWithOptions(ctx, key, SubscribeOptions{SkipInitial: true}, func(ctx context.Context, value Snapshot) {
		select {
		case updates <- value:
		case <-ctx.Done():
		}
	}); err != nil {
		t.Fatal(err)
	}
	if first, second := <-requests, <-requests; first == second {
		t.Fatal("Get and Subscribe reused a reply inbox")
	}
	select {
	case <-requests: // Poll has taken another snapshot with the same revision.
	case <-ctx.Done():
		t.Fatal("subscription did not poll")
	}
	assertUpdate := func(seq int64) {
		t.Helper()
		select {
		case value := <-updates:
			if value.Sequence != seq || value.Deleted != (seq == 3) {
				t.Fatalf("got sequence %d, deleted=%t; want sequence %d", value.Sequence, value.Deleted, seq)
			}
		case <-ctx.Done():
			t.Fatalf("missing notification for sequence %d", seq)
		}
	}
	revision.Store(2)
	assertUpdate(2)
	revision.Store(1)
	if value, err := c.Get(ctx, key); err != nil || value.Sequence != 2 {
		t.Fatalf("stale read: got sequence %d; error %v", value.Sequence, err)
	}
	revision.Store(3)
	assertUpdate(3)
	if value, err := c.Get(ctx, key); !errors.Is(err, ErrNotFound) || !value.Deleted {
		t.Fatalf("tombstone: deleted=%v, error=%v", value.Deleted, err)
	}
}
