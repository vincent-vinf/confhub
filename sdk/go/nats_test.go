package confhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	// HTTP mode must reject broker URLs: only NATS mode may see tls:// input.
	for _, options := range []Options{
		{Addresses: []string{"tls://broker"}},
		{Addresses: []string{"nats://broker"}},
	} {
		if client, err := New(options); err == nil || !strings.Contains(err.Error(), "tls://") {
			if client != nil {
				client.Stop()
			}
			t.Errorf("expected transport mismatch for %v, got %v", options.Addresses, err)
		}
	}

	// ConnectNATS owns every check that needs to dial, including addresses.
	ctx := context.Background()
	for _, addresses := range [][]string{{"https://server"}, {"tls://broker", "https://server"}, {"broker:4222"}, {}} {
		if conn, err := ConnectNATS(ctx, addresses, time.Second, NATSOptions{App: "app"}); err == nil {
			conn.Close()
			t.Errorf("expected NATS address rejection for %v", addresses)
		}
	}

	for _, options := range []Options{
		{Account: "user"}, {Username: "user"}, {Password: "password"},
		{Username: "user", Password: "password"},
	} {
		options.Addresses = []string{"tls://broker"}
		options.NATS = &NATSOptions{App: "app"}
		if c, err := New(options); err == nil || !strings.Contains(err.Error(), "credentials") {
			if c != nil {
				c.Stop()
			}
			t.Errorf("expected NATS credential rejection, got %v", err)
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
		{NATSOptions{}, "app"},
		{NATSOptions{App: "app*"}, "app"},
		{NATSOptions{App: "app.extra"}, "app"},
		{NATSOptions{App: "app\n"}, "app"},
		{NATSOptions{App: strings.Repeat("a", 65)}, "app"},
		{NATSOptions{App: strings.Repeat("a", 64)}, "CAFile"},
		{NATSOptions{App: "app", Subject: "custom.>"}, "subject"},
		{NATSOptions{App: "app", Subject: "custom..get"}, "subject"},
		{NATSOptions{App: "app", Subject: "custom. get"}, "subject"},
		{NATSOptions{App: "app", Subject: "custom.get+post"}, "subject"},
		{NATSOptions{App: "app", Subject: "_INBOX.app"}, "subject"},
		{NATSOptions{App: "app", Subject: "a." + strings.Repeat("a", 127)}, "subject"},
		{NATSOptions{App: "app", Subject: "a." + strings.Repeat("b", 126)}, "CAFile"},
		{NATSOptions{App: "app", PollInterval: 99 * time.Millisecond}, "poll interval"},
		{NATSOptions{App: "App-01_a"}, "CAFile"},
	} {
		conn, err := ConnectNATS(ctx, []string{"tls://broker"}, time.Second, tc.options)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			if conn != nil {
				conn.Close()
			}
			t.Errorf("options %+v: expected error mentioning %q, got %v", tc.options, tc.want, err)
		}
	}
}

func TestNATSTransportRequiresBorrowedConnection(t *testing.T) {
	if c, err := New(Options{Addresses: []string{"tls://broker"}, NATS: &NATSOptions{App: "app", CAFile: "ca", CertFile: "cert", KeyFile: "key"}}); err == nil || !strings.Contains(err.Error(), "Options.Conn") {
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
	if _, err := newNATSTransport(nil, NATSOptions{App: "app"}); err == nil || !strings.Contains(err.Error(), "Options.Conn") {
		t.Fatalf("nil connection must be rejected, got %v", err)
	}
	// A borrowed connection with the default inbox prefix cannot serve replies.
	if _, err := newNATSTransport(&nats.Conn{}, NATSOptions{App: "app"}); err == nil || !strings.Contains(err.Error(), "inbox prefix") {
		t.Fatalf("foreign inbox prefix must be rejected, got %v", err)
	}
	if _, err := newNATSTransport(&nats.Conn{}, NATSOptions{App: "app*"}); err == nil || !strings.Contains(err.Error(), "app") {
		t.Fatalf("invalid app must be rejected before the connection, got %v", err)
	}
}

func TestNATSCacheIsolation(t *testing.T) {
	dir := t.TempDir()
	address := "tls://broker:4222"
	baseline := natsTransport{subject: defaultNATSSubject + ".app", inboxPrefix: "_INBOX.confhub.app", certFingerprint: digest([]byte("cert A"))}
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
		func(n *natsTransport) { n.inboxPrefix = "_INBOX.confhub.other-app" },
		func(n *natsTransport) { n.certFingerprint = digest([]byte("cert B")) },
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
	keys := []Key{{Namespace: "public", Group: "DEFAULT_GROUP", Name: "one"}, {Namespace: "public", Group: "DEFAULT_GROUP", Name: "two"}}
	ok := `{"status":"ok","entries":[{"sequence":7,"revision":2,"id":"a"},{"sequence":8,"revision":3,"id":"b","deleted":true}]}`
	entries, err := decodeDigestReply(keys, []byte(ok), 1<<20)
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
		if _, err := decodeDigestReply(keys, []byte(tc.data), tc.limit); !errors.Is(err, tc.want) {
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
