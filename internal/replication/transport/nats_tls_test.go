package transport

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestRequiredTLSDoesNotSendConnectToPlaintextNATS(t *testing.T) {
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
		if _, err := fmt.Fprint(conn, "INFO {\"server_id\":\"test\",\"tls_required\":false,\"tls_available\":false}\r\n"); err != nil {
			read <- err
			return
		}
		n, err := conn.Read(make([]byte, 1))
		if n != 0 || err == nil {
			read <- errors.New("client sent data before verifying TLS")
			return
		}
		read <- nil
	}()
	options, err := (NATSClientTLS{Required: true}).Options()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := connectNATS(t.Context(), "nats://test:mock@"+listener.Addr().String(), options...)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, nats.ErrSecureConnWanted) {
		t.Fatalf("expected required TLS error, got %v", err)
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
}
