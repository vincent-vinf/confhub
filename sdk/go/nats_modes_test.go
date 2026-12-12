package confhub

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNATSConnectionModes(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	cert := server.TLS.Certificates[0]
	server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, scheme, user string
		serverTLS, trust   bool
		wrongHostname      bool
		want               error
	}{
		{name: "plaintext anonymous", scheme: "nats"},
		{name: "plaintext password", scheme: "nats", user: "reader"},
		{name: "TLS anonymous", scheme: "tls", serverTLS: true, trust: true},
		{name: "TLS password", scheme: "tls", user: "reader", serverTLS: true, trust: true},
		{name: "CA enables TLS on nats URL", scheme: "nats", serverTLS: true, trust: true},
		{name: "TLS without trusted CA", scheme: "tls", serverTLS: true, want: ErrUnavailable},
		{name: "TLS with the wrong server hostname", scheme: "tls", serverTLS: true, trust: true, wrongHostname: true, want: ErrUnavailable},
		{name: "TLS must not downgrade or send passwords to plaintext", scheme: "tls", user: "reader", want: errNATSListener},
		{name: "plaintext does not upgrade automatically", scheme: "nats", user: "reader", serverTLS: true, want: errNATSListener},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			opt := NATSOptions{User: tc.user}
			if tc.user != "" {
				opt.Password = "fixture-password"
			}
			if tc.trust {
				opt.CAFile = ca
			}
			result := make(chan error, 1)
			go func() {
				raw, err := listener.Accept()
				if err != nil {
					result <- err
					return
				}
				defer raw.Close()
				_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
				_, err = fmt.Fprintf(raw, "INFO {\"tls_required\":%t,\"auth_required\":%t,\"max_payload\":1048576}\r\n", tc.serverTLS, tc.user != "")
				if err != nil {
					result <- err
					return
				}
				var stream net.Conn = raw
				if tc.serverTLS {
					stream = tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
				}
				reader := bufio.NewReader(stream)
				line, err := reader.ReadString('\n')
				if tc.want != nil {
					if err == nil {
						result <- errors.New("client sent CONNECT despite TLS configuration mismatch")
						return
					}
					result <- nil
					return
				}
				var frame struct {
					User     string `json:"user"`
					Password string `json:"pass"`
				}
				data, ok := strings.CutPrefix(line, "CONNECT ")
				if err != nil || !ok || json.Unmarshal([]byte(data), &frame) != nil || frame.User != opt.User || frame.Password != opt.Password {
					result <- errors.New("unexpected CONNECT credentials or protocol frame")
					return
				}
				if ping, err := reader.ReadString('\n'); err != nil || ping != "PING\r\n" {
					result <- errors.New("expected PING after CONNECT")
					return
				}
				_, err = io.WriteString(stream, "PONG\r\n")
				result <- err
				for err == nil {
					var ping string
					if ping, err = reader.ReadString('\n'); err == nil && ping == "PING\r\n" {
						_, err = io.WriteString(stream, "PONG\r\n")
					}
				}
			}()

			host := listener.Addr().String()
			if tc.wrongHostname {
				host = strings.Replace(host, "127.0.0.1:", "localhost:", 1)
			}
			address := tc.scheme + "://" + host
			ctx, cancel := context.WithCancel(context.Background())
			conn, err := ConnectNATS(ctx, []string{address}, time.Second, opt)
			cancel() // The initial context must not govern the live socket.
			if conn != nil {
				defer conn.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("ConnectNATS: got %v, want %v", err, tc.want)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if conn != nil {
				if err := conn.FlushTimeout(time.Second); err != nil {
					t.Fatalf("initial cancellation affected the live connection: %v", err)
				}
				client, err := New(Options{Conn: conn, NATS: &NATSOptions{}, Addresses: []string{address}})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Stop()
				if client.nats.secure != tc.serverTLS {
					t.Fatal("borrowed client cache scope has the wrong TLS mode")
				}
			}
		})
	}
}

func TestNATSInitialCancellationInterruptsStalledHandshake(t *testing.T) {
	for _, stage := range []string{"INFO", "TLS", "PONG"} {
		t.Run(stage, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			address := "nats://" + listener.Addr().String()
			if stage == "TLS" {
				address = "tls://" + listener.Addr().String()
			}
			stalled := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					stalled <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				if stage != "INFO" {
					_, err = fmt.Fprintf(conn, "INFO {\"tls_required\":%t}\r\n", stage == "TLS")
				}
				if err == nil && stage == "TLS" {
					_, err = io.ReadFull(conn, make([]byte, 1)) // ClientHello, but no TLS reply.
				} else if err == nil && stage == "PONG" {
					reader := bufio.NewReader(conn)
					if _, err = reader.ReadString('\n'); err == nil {
						_, err = reader.ReadString('\n') // CONNECT and PING; no PONG.
					}
				}
				stalled <- err
				_, _ = io.Copy(io.Discard, conn)
			}()
			result := make(chan error, 1)
			go func() {
				conn, err := ConnectNATS(ctx, []string{address}, 4*time.Second, NATSOptions{})
				if conn != nil {
					conn.Close()
				}
				result <- err
			}()
			select {
			case err := <-stalled:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("broker did not reach the stall point")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("ConnectNATS: got %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ConnectNATS waited for the I/O timeout instead of cancellation")
			}
		})
	}
}
