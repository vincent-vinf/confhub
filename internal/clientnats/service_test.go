package clientnats

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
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

func TestRequireMTLSOptions(t *testing.T) {
	for _, options := range []Options{
		{URL: "nats://broker:4222", Subject: DefaultSubject},
		{URL: "tls://user:secret@broker:4222", Subject: DefaultSubject},
		{URL: "tls://broker:4222,nats://backup:4222", Subject: DefaultSubject},
		{URL: "tls://broker:4222", Subject: DefaultSubject, CAFile: "ca", CertFile: "cert"},
		{URL: "tls://broker:4222", Subject: "client.>"},
	} {
		if _, err := New(options); err == nil {
			t.Error("expected invalid options to fail")
		}
	}
}

const exampleRequest = `{"key":{"namespace":"public","group":"DEFAULT_GROUP","name":"svc"},"tags":{"env":"gray"}}`

func fixtureResolve(_ context.Context, key config.Key, tags map[string]string, _, _ string) (config.Effective, error) {
	if err := key.Validate(); err != nil {
		return config.Effective{}, err
	}
	if key.Name == "missing" {
		return config.Effective{Key: key, Sequence: 42, Deleted: true}, nil
	}
	return config.Effective{Key: key, Sequence: 42, Revision: 2, Format: "text", Content: strings.Repeat(tags["env"], 300000)}, nil
}

func TestAuthenticationErrorsAndCredentials(t *testing.T) {
	request := []byte(`{"key":{"namespace":"public","group":"DEFAULT_GROUP","name":"svc"},"tags":{},"username":"reader","password":"secret"}`)
	for _, tc := range []struct {
		err    error
		marker string
	}{{ErrUnauthorized, "A"}, {ErrForbidden, "D"}, {errors.New("unavailable"), "E"}} {
		var reply []byte
		resolve := func(_ context.Context, _ config.Key, _ map[string]string, username, password string) (config.Effective, error) {
			if username != "reader" || password != "secret" {
				t.Fatalf("credentials not decoded: %q/%q", username, password)
			}
			return config.Effective{}, tc.err
		}
		respond(t.Context(), &nats.Msg{Reply: "_INBOX.example_app.1", Data: request}, resolve, maxFrame*2, func(_ string, data []byte) error {
			reply = data
			return nil
		})
		if string(reply) != tc.marker {
			t.Fatalf("error %v produced %q, want %q", tc.err, reply, tc.marker)
		}
	}
}

func TestResponseFraming(t *testing.T) {
	var wire []byte
	frames := 0
	reply := "_INBOX.example_app.1"
	respond(t.Context(), &nats.Msg{Reply: reply, Data: []byte(exampleRequest)}, fixtureResolve, maxFrame*2, func(subject string, data []byte) error {
		if subject != reply || len(data) > maxFrame || len(data) <= frameHeader || (data[0] != 'C' && data[0] != 'F') {
			t.Fatalf("invalid frame: subject %q, size %d", subject, len(data))
		}
		if len(wire) != (maxFrame-frameHeader)*frames || int(binary.BigEndian.Uint32(data[1:frameHeader])) != len(wire) {
			t.Fatal("incorrect byte offset or continuation after final frame")
		}
		frames++
		wire = append(wire, data[frameHeader:]...)
		return nil
	})
	var got config.Effective
	if err := json.Unmarshal(wire, &got); err != nil || got.Content != strings.Repeat("gray", 300000) || frames < 2 {
		t.Fatalf("incorrect assembled payload: %d bytes, %d frames, error %v", len(wire), frames, err)
	}
}

// Run against deploy/nats-client.conf.example with an actual broker. This
// distinguishes encryption from mutual authentication and verifies isolation.
func TestRealMTLSBroker(t *testing.T) {
	address, dir := os.Getenv("CONFHUB_TEST_CLIENT_NATS_URL"), os.Getenv("CONFHUB_TEST_CLIENT_NATS_CERTS")
	if address == "" || dir == "" {
		t.Skip("set CONFHUB_TEST_CLIENT_NATS_URL and CONFHUB_TEST_CLIENT_NATS_CERTS")
	}
	options := Options{URL: address, Subject: DefaultSubject, CAFile: filepath.Join(dir, "ca.crt"), CertFile: filepath.Join(dir, "confhub.crt"), KeyFile: filepath.Join(dir, "confhub.key")}
	svc, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	stop := make(chan struct{})
	go func() { defer close(stop); svc.Run(ctx, fixtureResolve) }()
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
	err = unauthorized.serve(check, fixtureResolve)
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
	conn, err := nats.Connect(address, nats.NoReconnect(), nats.Secure(secure("example_app", true)), nats.PermissionErrOnSubscribe(true))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if sub, err := conn.SubscribeSync("_INBOX.another_app.*"); err == nil {
		if _, err = sub.NextMsg(250 * time.Millisecond); err == nats.ErrTimeout || err == nil {
			t.Fatal("expected cross-app subscription to be denied")
		}
	}
	victim, err := nats.Connect(address, nats.NoReconnect(), nats.Secure(secure("another_app", true)))
	if err != nil {
		t.Fatal(err)
	}
	defer victim.Close()
	victimReply := "_INBOX.another_app." + strings.TrimPrefix(nats.NewInbox(), "_INBOX.")
	victimSub, err := victim.SubscribeSync(victimReply)
	if err != nil {
		t.Fatal(err)
	}
	if err := victim.FlushTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	// The app can publish a request with a foreign reply field, but the
	// responder must not deliver anything to that foreign inbox.
	if err := conn.PublishRequest(DefaultSubject+".example_app", victimReply, []byte(exampleRequest)); err != nil {
		t.Fatal(err)
	}
	// Forging the request subject as well must fail at the broker ACL.
	if err := conn.PublishRequest(DefaultSubject+".another_app", victimReply, []byte(exampleRequest)); err != nil {
		t.Fatal(err)
	}
	if err := conn.FlushTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := victimSub.NextMsg(300 * time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
		t.Fatalf("expected no reply to the foreign inbox, got %v", err)
	}
	if err := victim.PublishRequest(DefaultSubject+".another_app", victimReply, []byte(exampleRequest)); err != nil {
		t.Fatal(err)
	}
	if msg, err := victimSub.NextMsg(time.Second); err != nil || len(msg.Data) <= frameHeader || msg.Data[0] != 'C' {
		t.Fatalf("legitimate request after inbox mismatch failed: %v", err)
	}

	request := func(key string) config.Effective {
		t.Helper()
		inbox := "_INBOX.example_app." + strings.TrimPrefix(nats.NewInbox(), "_INBOX.")
		sub, err := conn.SubscribeSync(inbox)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
		if err = conn.PublishRequest(DefaultSubject+".example_app", inbox, []byte(strings.Replace(exampleRequest, `"svc"`, `"`+key+`"`, 1))); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		for {
			m, err := sub.NextMsgWithContext(ctx)
			if err != nil || len(m.Data) <= frameHeader || int(binary.BigEndian.Uint32(m.Data[1:frameHeader])) != len(raw) {
				t.Fatalf("invalid response frame: %v", err)
			}
			raw = append(raw, m.Data[frameHeader:]...)
			if m.Data[0] == 'F' {
				break
			}
			if m.Data[0] != 'C' {
				t.Fatal("invalid continuation frame")
			}
		}
		var output config.Effective
		if err := json.Unmarshal(raw, &output); err != nil {
			t.Fatal(err)
		}
		return output
	}
	if got := request("svc"); got.Deleted || got.Content != strings.Repeat("gray", 300000) {
		t.Fatal("large tagged snapshot did not survive NATS framing")
	}
	if got := request("missing"); !got.Deleted || got.Sequence != 42 {
		t.Fatal("NATS read did not preserve the tombstone")
	}
}
