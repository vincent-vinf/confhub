package confhub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	defaultNATSSubject  = "confhub.client.v1.get"
	maxNATSChunkBytes   = 32 << 10
	natsFrameHeader     = 5 // Marker and uint32 big-endian byte offset.
	maxNATSReplyBytes   = 192
	maxNATSSubjectBytes = 128
	// nats.Conn.NewInbox appends a dot and a 22-byte NUID.
	natsInboxSuffixBytes = 1 + 22
)

var (
	natsInboxPattern   = regexp.MustCompile(`^_INBOX\.[A-Za-z0-9_-]+$`)
	natsSubjectPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// NATSOptions configures verified mutual TLS and polling for the NATS transport.
// CAFile, CertFile and KeyFile name PEM files; InboxPrefix is required.
type NATSOptions struct {
	CAFile, CertFile, KeyFile string
	InboxPrefix               string
	// Subject is the request prefix (default confhub.client.v1.get). The SDK
	// appends the app token from InboxPrefix to every request subject.
	Subject string
	// PollInterval defaults to 2 seconds and must be at least 100 milliseconds.
	PollInterval time.Duration
}

type natsTransport struct {
	conn        *nats.Conn
	inboxPrefix string
	subject     string
	username    string
	password    string
	// Fingerprint the leaf DER rather than the file path or PEM encoding.
	certFingerprint string
	pollInterval    time.Duration
}

func natsAddress(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || !strings.HasPrefix(address, "tls://") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || strings.ContainsAny(address, ",?#") {
		return "", fmt.Errorf("confhub: invalid NATS tls:// address")
	}
	port := u.Port()
	if port == "" {
		port = "4222"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", fmt.Errorf("confhub: invalid NATS port")
	}
	u.Host = net.JoinHostPort(u.Hostname(), strconv.FormatUint(n, 10))
	u.Path, u.RawPath = "", ""
	return u.String(), nil
}

func literalNATSSubject(subject string) bool {
	return len(subject) <= maxNATSSubjectBytes && !strings.HasPrefix(subject, "_INBOX.") && natsSubjectPattern.MatchString(subject)
}

// The NATS library keeps Secure enabled for the entire connection (including
// reconnects). Also restrict dialing to configured hosts, even if an INFO
// update advertises additional brokers. The library still performs TLS.
type natsDialer struct {
	ctx       context.Context
	allowed   map[string]bool
	netDialer net.Dialer
}

func (d *natsDialer) Dial(network, address string) (net.Conn, error) {
	if !d.allowed[address] {
		return nil, fmt.Errorf("confhub: NATS broker is not explicitly configured")
	}
	return d.netDialer.DialContext(d.ctx, network, address)
}

func connectNATS(ctx context.Context, addresses []string, timeout time.Duration, options NATSOptions) (*natsTransport, error) {
	if !natsInboxPattern.MatchString(options.InboxPrefix) {
		return nil, fmt.Errorf("confhub: NATS inbox prefix must be _INBOX.<token> (letters, digits, _ or -)")
	}
	if len(options.InboxPrefix) > maxNATSReplyBytes-natsInboxSuffixBytes {
		return nil, fmt.Errorf("confhub: NATS inbox prefix is too long for a %d-byte reply subject", maxNATSReplyBytes)
	}
	if options.Subject == "" {
		options.Subject = defaultNATSSubject
	}
	if !literalNATSSubject(options.Subject) {
		return nil, fmt.Errorf("confhub: NATS subject must be at most %d bytes, use literal tokens (letters, digits, _ or -), and not start with _INBOX.", maxNATSSubjectBytes)
	}
	if options.PollInterval == 0 {
		options.PollInterval = 2 * time.Second
	}
	if options.PollInterval < 100*time.Millisecond {
		return nil, fmt.Errorf("confhub: NATS poll interval must be at least 100ms")
	}
	if options.CAFile == "" || options.CertFile == "" || options.KeyFile == "" {
		return nil, fmt.Errorf("confhub: NATS requires CAFile, CertFile and KeyFile")
	}
	pem, err := os.ReadFile(options.CAFile)
	if err != nil {
		return nil, fmt.Errorf("confhub: read NATS CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("confhub: invalid NATS CA PEM")
	}
	cert, err := tls.LoadX509KeyPair(options.CertFile, options.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("confhub: load NATS client key pair: %w", err)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{cert}}
	dialer := &natsDialer{ctx: ctx, allowed: make(map[string]bool), netDialer: net.Dialer{Timeout: timeout}}
	for _, address := range addresses {
		u, _ := url.Parse(address)
		dialer.allowed[u.Host] = true
	}
	conn, err := nats.Connect(strings.Join(addresses, ","), nats.Secure(tlsConfig),
		nats.SetCustomDialer(dialer), nats.SkipHostLookup(), nats.Timeout(timeout),
		nats.MaxReconnects(-1), nats.RetryOnFailedConnect(true), nats.ReconnectBufSize(-1),
		nats.CustomInboxPrefix(options.InboxPrefix), nats.SyncQueueLen(8192))
	if err != nil {
		return nil, fmt.Errorf("confhub: connect NATS: %w", err)
	}
	return &natsTransport{
		conn: conn, inboxPrefix: options.InboxPrefix, subject: options.Subject + "." + strings.TrimPrefix(options.InboxPrefix, "_INBOX."),
		certFingerprint: digest(cert.Certificate[0]), pollInterval: options.PollInterval,
	}, nil
}

func (t *natsTransport) get(ctx context.Context, key Key, tags string) (Snapshot, error) {
	if ctx.Err() != nil || !t.conn.IsConnected() {
		return Snapshot{}, ErrUnavailable
	}
	request, err := json.Marshal(struct {
		Key      Key             `json:"key"`
		Tags     json.RawMessage `json:"tags"`
		Username string          `json:"username,omitempty"`
		Password string          `json:"password,omitempty"`
	}{key, json.RawMessage(tags), t.username, t.password})
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	inbox := t.conn.NewInbox()
	if len(inbox) > maxNATSReplyBytes {
		return Snapshot{}, ErrUnavailable
	}
	sub, err := t.conn.SubscribeSync(inbox)
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	defer sub.Unsubscribe()
	if sub.SetPendingLimits(8192, 2*maxWireBytes) != nil {
		return Snapshot{}, ErrUnavailable
	}
	// SUB and PUB are transmitted in that order on the connection. A single
	// Request would unsubscribe after the first chunk.
	if err := t.conn.PublishRequest(t.subject, inbox, request); err != nil {
		return Snapshot{}, ErrUnavailable
	}
	snapshot, err := receiveNATSSnapshot(ctx, key, sub.NextMsgWithContext)
	if err != nil {
		return Snapshot{}, err
	}
	// A slow consumer can drop a chunk and later receive a final marker.
	// Never accept the remaining bytes, even if they still parse as JSON.
	if dropped, err := sub.Dropped(); err != nil || dropped != 0 {
		return Snapshot{}, ErrUnavailable
	}
	return snapshot, nil
}

func receiveNATSSnapshot(ctx context.Context, key Key, next func(context.Context) (*nats.Msg, error)) (Snapshot, error) {
	var raw []byte
	for {
		if ctx.Err() != nil {
			return Snapshot{}, ErrUnavailable
		}
		msg, err := next(ctx) // Also returns ErrNoResponders for a broker 503.
		if err != nil || len(msg.Data) == 0 || len(msg.Data) > maxNATSChunkBytes {
			return Snapshot{}, ErrUnavailable
		}
		marker := msg.Data[0]
		if marker == 'A' {
			return Snapshot{}, ErrUnauthorized
		}
		if marker == 'D' {
			return Snapshot{}, ErrForbidden
		}
		// E is a single-byte unavailable reply, not a tombstone. Invalid frames
		// also fail the pull so Get may use an existing cached snapshot.
		if (marker != 'C' && marker != 'F') || len(msg.Data) < natsFrameHeader {
			return Snapshot{}, ErrUnavailable
		}
		offset := binary.BigEndian.Uint32(msg.Data[1:natsFrameHeader])
		chunk := msg.Data[natsFrameHeader:]
		if offset != uint32(len(raw)) || len(chunk) > maxWireBytes-len(raw) || (marker == 'C' && len(chunk) == 0) {
			return Snapshot{}, ErrUnavailable
		}
		raw = append(raw, chunk...)
		if marker == 'F' {
			var snapshot Snapshot
			if json.Unmarshal(raw, &snapshot) != nil || !snapshot.valid(key) {
				return Snapshot{}, ErrUnavailable
			}
			return snapshot, nil
		}
	}
}

func (c *Client) pollNATS(key Key, sub *subscription) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.nats.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-sub.ctx.Done():
			return
		case <-ticker.C:
			value, err := c.Get(sub.ctx, key)
			if err != nil && err != ErrNotFound {
				if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrForbidden) {
					c.report(err)
				}
				continue
			}
			c.mu.Lock()
			if c.subscriptions[key] == sub && sub.ctx.Err() == nil && c.ctx.Err() == nil {
				// A concurrent Get may have advanced the cache since this poll.
				current := c.records[key]
				source := current.Source
				current.Source = value.Source
				if current != value {
					current.Source = source
					value = current
				}
				c.enqueueLocked(sub, value)
			}
			c.mu.Unlock()
		}
	}
}
