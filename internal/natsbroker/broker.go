// Package natsbroker configures server-side password-only NATS connections.
package natsbroker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"
)

// ErrIncompatibleListener identifies a broker that did not advertise password-only transport.
var ErrIncompatibleListener = errors.New("NATS broker must be a plaintext authenticated listener")

// ParseAddresses validates and normalizes a comma-separated list of plaintext
// NATS seed URLs. Errors do not include the input, which may contain secrets.
func ParseAddresses(address string) (string, error) {
	seeds := strings.Split(address, ",")
	for i, seed := range seeds {
		seed = strings.TrimSpace(seed)
		u, err := url.Parse(seed)
		if err != nil || !strings.HasPrefix(seed, "nats://") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(seed, "?#") || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
			return "", errors.New("invalid NATS URL: use nats:// without credentials, query, fragment or non-root path")
		}
		port := u.Port()
		if port == "" {
			if strings.HasSuffix(u.Host, ":") {
				return "", errors.New("invalid NATS URL port")
			}
			port = strconv.Itoa(nats.DefaultPort)
		}
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return "", errors.New("invalid NATS URL port")
		}
		host := u.Hostname()
		if strings.HasPrefix(u.Host, "[") {
			if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
				return "", errors.New("invalid NATS URL host")
			}
		} else if strings.Contains(host, ":") {
			return "", errors.New("invalid NATS URL host")
		}
		seeds[i] = (&url.URL{Scheme: "nats", Host: net.JoinHostPort(host, strconv.FormatUint(number, 10))}).String()
	}
	return strings.Join(seeds, ","), nil
}

// DialOption limits dials to the configured seeds and rejects TLS and anonymous
// brokers before nats.go can send CONNECT. This is for callers using NoReconnect
// and should be applied after nats.Timeout so the dialer uses the same timeout.
func DialOption(ctx context.Context, addresses string) nats.Option {
	return func(o *nats.Options) error {
		servers, err := ParseAddresses(addresses)
		if err != nil {
			return err
		}
		allowed := make(map[string]bool)
		for _, server := range strings.Split(servers, ",") {
			u, err := url.Parse(server)
			if err != nil {
				return err
			}
			allowed[u.Host] = true
		}
		// Resolve seed hostnames inside net.Dialer, not before applying the allowlist.
		o.SkipHostLookup = true
		o.CustomDialer = &dialer{ctx: ctx, net: net.Dialer{Timeout: o.Timeout}, allowed: allowed}
		return nil
	}
}

type dialer struct {
	ctx     context.Context
	net     net.Dialer
	allowed map[string]bool
}

func (d *dialer) Dial(network, address string) (net.Conn, error) {
	if !d.allowed[address] {
		return nil, errors.New("NATS broker is not an explicitly configured seed")
	}
	conn, err := d.net.DialContext(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &passwordConn{Conn: conn}, nil
}

type passwordConn struct {
	net.Conn
	reader io.Reader
}

// nats.go calls Read with its handshake deadline already set. A bounded read
// of the first INFO line prevents both auto-TLS and passwords sent to an
// anonymous listener; replay valid INFO and preserve any bytes read past it.
func (c *passwordConn) Read(p []byte) (int, error) {
	if c.reader == nil {
		reader := bufio.NewReaderSize(c.Conn, 64<<10)
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		var info struct {
			AuthRequired bool `json:"auth_required"`
			TLSRequired  bool `json:"tls_required"`
		}
		data, ok := bytes.CutPrefix(line, []byte("INFO "))
		if !ok || json.Unmarshal(data, &info) != nil || !info.AuthRequired || info.TLSRequired {
			return 0, ErrIncompatibleListener
		}
		c.reader = io.MultiReader(bytes.NewReader(bytes.Clone(line)), reader)
	}
	return c.reader.Read(p)
}
