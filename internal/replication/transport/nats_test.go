package transport

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestValidateNATSAddress(t *testing.T) {
	for _, address := range []string{
		"nats://broker", " nats://broker1, nats://[::1]:4222/ ",
	} {
		if err := ValidateNATSAddress(address); err != nil {
			t.Errorf("ValidateNATSAddress(%q): %v", address, err)
		}
	}
	for _, address := range []string{
		"", "broker:4222", "nats://", "nats://broker,", "nats://broker,,nats://other",
		"tls://broker", "ws://broker", "nats://broker,tls://other", "nats://[::1]:65536",
		"nats://broker:0", "nats://broker:", "nats://broker:no", "nats://::1",
		"nats://broker/path", "nats://broker/%2f", "nats://broker?", "nats://broker#",
		"nats://broker?key=value", "nats://broker#fragment",
		"nats://@broker", "nats://user@broker", "nats://user:secret@broker", "nats://broker,nats://user:secret@other",
	} {
		err := ValidateNATSAddress(address)
		if err == nil {
			t.Errorf("ValidateNATSAddress(%q) accepted invalid address", address)
		} else if strings.Contains(err.Error(), "secret") {
			t.Error("validation error disclosed URL credentials")
		}
	}
}

func TestConnectNATSSanitizesBrokerHandshakeError(t *testing.T) {
	for _, tc := range []struct {
		name, brokerText, want string
		sentinel               error
	}{
		{"unexpected text", "broker echoed broker-password and replication-token", "NATS replication broker connection failed", nil},
		{"authorization", "Authorization Violation", nats.ErrAuthorization.Error(), nats.ErrAuthorization},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			broker := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					broker <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err := fmt.Fprint(conn, "INFO {\"auth_required\":true}\r\n"); err != nil {
					broker <- err
					return
				}
				reader := bufio.NewReader(conn)
				for range 2 { // CONNECT and PING
					if _, err := reader.ReadString('\n'); err != nil {
						broker <- err
						return
					}
				}
				_, err = fmt.Fprintf(conn, "-ERR '%s'\r\n", tc.brokerText)
				broker <- err
			}()
			nc, err := connectNATS(t.Context(), "nats://"+listener.Addr().String(), NATSAuth{User: "test", Password: "broker-password"})
			if nc != nil {
				nc.Close()
			}
			if err := <-broker; err != nil {
				t.Fatal(err)
			}
			if err == nil || err.Error() != tc.want || (tc.sentinel != nil && !errors.Is(err, tc.sentinel)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestConnectNATSRequiresBothCredentials(t *testing.T) {
	for _, auth := range []NATSAuth{{}, {User: "user"}, {Password: "secret"}, {User: " ", Password: "secret"}} {
		nc, err := connectNATS(t.Context(), "nats://broker", auth)
		if nc != nil {
			nc.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "requires a broker user and password") {
			t.Fatalf("expected missing credentials error, got %v", err)
		}
	}
}

func TestConnectNATSRejectsIncompatibleBrokersBeforeSendingCredentials(t *testing.T) {
	for name, flags := range map[string]string{
		"TLS required": `"auth_required":true,"tls_required":true`,
		"anonymous":    `"auth_required":false,"tls_required":false`,
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			read := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					read <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err := fmt.Fprintf(conn, "INFO {\"server_id\":\"test\",%s}\r\n", flags); err != nil {
					read <- err
					return
				}
				if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
					read <- fmt.Errorf("client did not close without sending data: read %d bytes, error %v", n, err)
					return
				}
				read <- nil
			}()
			nc, err := connectNATS(t.Context(), "nats://"+listener.Addr().String(), NATSAuth{User: "test", Password: "mock"})
			if nc != nil {
				nc.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "must be a plaintext authenticated listener") {
				t.Fatalf("expected incompatible broker rejection, got %v", err)
			}
			if err := <-read; err != nil {
				t.Fatal(err)
			}
		})
	}
}
