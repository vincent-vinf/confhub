package transport

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"github.com/nats-io/nats.go"
)

// NATSClientTLS configures server-verified TLS for NATS replication. A custom
// CA bundle replaces the system trust store, and a client identity is optional.
type NATSClientTLS struct {
	Required                  bool
	CAFile, CertFile, KeyFile string
}

func (c NATSClientTLS) Options() ([]nats.Option, error) {
	if (c.CertFile == "") != (c.KeyFile == "") {
		return nil, errors.New("replication TLS client certificate and key must be configured together")
	}
	if !c.Required && c.CAFile == "" && c.CertFile == "" {
		return nil, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read replication TLS CA: %w", err)
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("replication TLS CA file contains no PEM certificates")
		}
	}
	if c.CertFile != "" {
		pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load replication TLS client certificate/key: %w", err)
		}
		config.Certificates = []tls.Certificate{pair}
	}
	return []nats.Option{nats.Secure(config)}, nil
}
