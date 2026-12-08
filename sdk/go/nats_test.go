package confhub

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestNATSOptionValidation(t *testing.T) {
	for _, options := range []Options{
		{Addresses: []string{"tls://broker"}},
		{Addresses: []string{"nats://broker"}},
		{Addresses: []string{"https://server"}, NATS: &NATSOptions{InboxPrefix: "_INBOX.app"}},
		{Addresses: []string{"tls://broker", "https://server"}, NATS: &NATSOptions{InboxPrefix: "_INBOX.app"}},
	} {
		if client, err := New(options); err == nil || !strings.Contains(err.Error(), "tls://") {
			if client != nil {
				client.Stop()
			}
			t.Errorf("expected transport mismatch for %v, got %v", options.Addresses, err)
		}
	}

	for _, address := range []string{"broker:4222", "nats://broker:4222", "http://broker:4222", "wss://broker:4222", "tls://user@broker", "tls://broker?", "tls://broker/path", "tls://broker,nats://other", "tls://broker:65536"} {
		if _, err := natsAddress(address); err == nil {
			t.Errorf("accepted address %q", address)
		}
	}
	if address, err := natsAddress("tls://[::1]"); err != nil || address != "tls://[::1]:4222" {
		t.Fatalf("IPv6 default port: %q, %v", address, err)
	}
	for _, tc := range []struct {
		options NATSOptions
		want    string
	}{
		{NATSOptions{}, "inbox prefix"},
		{NATSOptions{InboxPrefix: "_INBOX.app.*"}, "inbox prefix"},
		{NATSOptions{InboxPrefix: "_INBOX.app.extra"}, "inbox prefix"},
		{NATSOptions{InboxPrefix: "_INBOX." + strings.Repeat("a", 163)}, "too long"},
		{NATSOptions{InboxPrefix: "_INBOX." + strings.Repeat("a", 162)}, "CAFile"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "custom.>"}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "custom..get"}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "custom. get"}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "custom.get+post"}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "_INBOX.app"}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "a." + strings.Repeat("a", 127)}, "subject"},
		{NATSOptions{InboxPrefix: "_INBOX.app", Subject: "a." + strings.Repeat("b", 126)}, "CAFile"},
		{NATSOptions{InboxPrefix: "_INBOX.app", PollInterval: 99 * time.Millisecond}, "poll interval"},
		{NATSOptions{InboxPrefix: "_INBOX.app-01_a"}, "CAFile"},
	} {
		c, err := New(Options{Addresses: []string{"tls://broker"}, NATS: &tc.options})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			if c != nil {
				c.Stop()
			}
			t.Errorf("options %+v: expected error mentioning %q, got %v", tc.options, tc.want, err)
		}
	}
}

func TestNATSCacheIsolation(t *testing.T) {
	dir := t.TempDir()
	address := "tls://broker:4222"
	baseline := natsTransport{subject: defaultNATSSubject, inboxPrefix: "_INBOX.app", certFingerprint: digest([]byte("cert A"))}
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
		func(n *natsTransport) { n.subject = "custom.get" },
		func(n *natsTransport) { n.inboxPrefix = "_INBOX.other-app" },
		func(n *natsTransport) { n.certFingerprint = digest([]byte("cert B")) },
		func(n *natsTransport) { n.username = "other-user" },
	} {
		changed := baseline
		change(&changed)
		if cachePath(&changed) == original {
			t.Errorf("changed identity shares original cache: %+v", changed)
		}
	}
	copied := baseline
	if cachePath(&copied) != original {
		t.Error("identical authorization context did not reuse cache")
	}
}

func testNATSFrame(marker byte, offset int, payload []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{marker}, uint32(offset)), payload...)
}

func TestReceiveNATSSnapshot(t *testing.T) {
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config"}
	want := Snapshot{Key: key, ID: "config-id", Sequence: 2, Revision: 2, Version: 1, Format: "text", Content: strings.Repeat("\x00", 40000)}
	wire, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var chunks [][]byte
	framePayload := maxNATSChunkBytes - 5
	offset := 0
	for len(wire) > framePayload {
		chunks = append(chunks, testNATSFrame('C', offset, wire[:framePayload]))
		wire = wire[framePayload:]
		offset += framePayload
	}
	chunks = append(chunks, testNATSFrame('F', offset, wire))
	deleted := Snapshot{Key: key, Sequence: 3, Deleted: true}
	tombstone, err := json.Marshal(deleted)
	if err != nil {
		t.Fatal(err)
	}
	oversize := append(tombstone, []byte(strings.Repeat(" ", framePayload+1-len(tombstone)))...)
	mid := len(tombstone) / 2
	tooMuchData := make([][]byte, 258)
	full := make([]byte, framePayload)
	for i := range tooMuchData {
		tooMuchData[i] = testNATSFrame('C', i*len(full), full)
	}
	for _, tc := range []struct {
		name    string
		chunks  [][]byte
		end     error
		want    Snapshot
		wantErr error
	}{
		{"ordered chunks", chunks, nil, want, nil},
		{"tombstone", [][]byte{testNATSFrame('F', 0, tombstone)}, nil, deleted, nil},
		{"unavailable", [][]byte{[]byte("E")}, nil, Snapshot{}, ErrUnavailable},
		{"unauthorized", [][]byte{[]byte("A")}, nil, Snapshot{}, ErrUnauthorized},
		{"forbidden", [][]byte{[]byte("D")}, nil, Snapshot{}, ErrForbidden},
		{"no responders", nil, nats.ErrNoResponders, Snapshot{}, ErrUnavailable},
		{"timeout before final", chunks[:len(chunks)-1], context.DeadlineExceeded, Snapshot{}, ErrUnavailable},
		{"unknown marker", [][]byte{testNATSFrame('X', 0, tombstone)}, nil, Snapshot{}, ErrUnavailable},
		{"missing offset", [][]byte{[]byte("F{}")}, nil, Snapshot{}, ErrUnavailable},
		{"nonzero first offset", [][]byte{testNATSFrame('F', 1, tombstone)}, nil, Snapshot{}, ErrUnavailable},
		{"duplicate frame", [][]byte{chunks[0], chunks[0]}, nil, Snapshot{}, ErrUnavailable},
		{"reordered frames", [][]byte{chunks[0], chunks[2], chunks[1]}, nil, Snapshot{}, ErrUnavailable},
		{"gap before final", [][]byte{testNATSFrame('C', 0, tombstone[:mid]), testNATSFrame('F', mid+1, tombstone[mid:])}, nil, Snapshot{}, ErrUnavailable},
		{"empty continuation", [][]byte{testNATSFrame('C', 0, nil)}, nil, Snapshot{}, ErrUnavailable},
		{"bad JSON", [][]byte{testNATSFrame('F', 0, []byte("{}{}"))}, nil, Snapshot{}, ErrUnavailable},
		{"oversize chunk", [][]byte{testNATSFrame('F', 0, oversize)}, nil, Snapshot{}, ErrUnavailable},
		{"oversize stream", tooMuchData, nil, Snapshot{}, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := receiveNATSSnapshot(context.Background(), key, func(context.Context) (*nats.Msg, error) {
				if len(tc.chunks) == 0 {
					if tc.end == nil {
						t.Fatal("read past the end of the response")
					}
					return nil, tc.end
				}
				msg := &nats.Msg{Data: tc.chunks[0]}
				tc.chunks = tc.chunks[1:]
				return msg, nil
			})
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Errorf("receive result mismatch: error=%v, sequence=%d, content bytes=%d", err, got.Sequence, len(got.Content))
			}
		})
	}
}
