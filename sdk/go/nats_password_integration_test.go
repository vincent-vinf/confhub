package confhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Exercises real broker ACLs and reconnects without depending on an existing
// deployment. The broker executable is optional for SDK-only test runs.
func TestNATSPasswordACLAndReconnect(t *testing.T) {
	binary, err := exec.LookPath("nats-server")
	if err != nil {
		t.Skip("nats-server executable not on PATH")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	servers := []string{"nats://" + address}
	configFile := filepath.Join(t.TempDir(), "nats.conf")
	const site = "confhub.client.v2.test"
	startBroker := func(password, group string) func() {
		t.Helper()
		config := fmt.Sprintf(`listen: %q
			authorization { users: [
				{ user: responder, password: responder-fixture },
				{ user: reader, password: %q, permissions: {
					publish: [%q], subscribe: [%q]
				} }
			] }`, address, password, site+".read.fleet."+group, replyPrefixFor(site)+".read.fleet."+group+".*")
		if err := os.WriteFile(configFile, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "-c", configFile)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		stop := func() { once.Do(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }) }
		t.Cleanup(stop)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond); err == nil {
				_ = conn.Close()
				return stop
			}
		}
		t.Fatal("test broker did not start")
		return stop
	}

	const password = "reader-fixture"
	stop := startBroker(password, "edge-01")
	options := NATSOptions{User: "reader", Password: password, Subject: site}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wrong := options
	wrong.Password = "wrong-password-fixture"
	if conn, err := ConnectNATS(ctx, servers, time.Second, wrong); conn != nil || !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), wrong.Password) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("wrong password must fail synchronously with redacted ErrUnauthorized: %v", err)
	}
	initial, finish := context.WithCancel(ctx)
	conn, err := ConnectNATS(initial, servers, time.Second, options)
	finish() // Reconnect must not reuse the first dial's context.
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	key := Key{Namespace: "fleet", Group: "edge-01", Name: "configuration"}
	responder, err := ConnectNATS(ctx, servers, time.Second, NATSOptions{User: "responder", Password: "responder-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = responder.Subscribe(site+".read.*.*", func(msg *nats.Msg) {
		_, group, _ := natsGroupFromSubject(site, msg.Subject)
		value := Snapshot{Key: Key{Namespace: key.Namespace, Group: group, Name: key.Name}, ID: "initial", Sequence: 1, Version: 1, Revision: 1, Content: "online", Format: "text"}
		raw, _ := json.Marshal(struct {
			Status   string   `json:"status"`
			Snapshot Snapshot `json:"snapshot"`
		}{"ok", value})
		_ = msg.Respond(raw)
	})
	defer responder.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := responder.FlushWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	clientOptions := Options{NATS: &NATSOptions{Subject: site}, Conn: conn, Timeout: 300 * time.Millisecond, CacheDir: t.TempDir()}
	newClient := func() *Client {
		t.Helper()
		client, err := New(clientOptions)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close(context.Background()) })
		return client
	}
	client := newClient()
	if value, err := client.Get(ctx, key); err != nil || value.Source != Online {
		t.Fatalf("allowed group read did not return online data: %v", err)
	}
	if _, err := os.Stat(client.cacheFile(key)); err != nil {
		t.Fatalf("test did not populate persistent cache: %v", err)
	}
	denied := key
	denied.Group = "edge-01-agent"
	if value, err := client.Get(ctx, denied); !errors.Is(err, ErrForbidden) || value != (Snapshot{}) {
		t.Fatalf("broker denied group: snapshot=%t, error=%v", value != (Snapshot{}), err)
	}
	responder.Close()
	stop()
	stop = startBroker(password, "edge-01-agent")
	for !conn.IsConnected() || conn.Stats().Reconnects == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("password-authenticated connection did not reconnect")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cold := newClient()
	if cold.cachePath != client.cachePath {
		t.Fatal("fresh client should share the authenticated account's cache directory")
	}
	for _, c := range []*Client{client, cold} {
		if value, err := c.Get(ctx, key); !errors.Is(err, ErrForbidden) || value != (Snapshot{}) {
			t.Fatalf("revoked read after reconnect: snapshot=%t, error=%v", value != (Snapshot{}), err)
		}
	}

	stop()
	const rotatedPassword = "rotated-reader-fixture"
	_ = startBroker(rotatedPassword, "edge-01")
	for !errors.Is(conn.LastError(), nats.ErrAuthorization) {
		select {
		case <-ctx.Done():
			t.Fatal("old connection did not encounter authentication failure after rotation")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if value, err := client.Get(ctx, key); !errors.Is(err, ErrUnauthorized) || value != (Snapshot{}) {
		t.Fatalf("authentication failed after rotation: snapshot=%t, error=%v", value != (Snapshot{}), err)
	}
	options.Password = rotatedPassword
	rotated, err := ConnectNATS(ctx, servers, time.Second, options)
	if err != nil {
		t.Fatal(err)
	}
	defer rotated.Close()
	clientOptions.Conn = rotated
	if fresh := newClient(); fresh.cachePath != client.cachePath {
		t.Fatal("rotating the password must not change the cache identity")
	}
}
