package confhub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	defaultNATSSubject  = "confhub.client.v1.get"
	maxNATSRequestBytes = 256 << 10
	maxNATSSubjectBytes = 128
)

var (
	natsAppPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	natsSubjectPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// NATSOptions configures verified mutual TLS and polling for the NATS transport.
// App is required. CAFile, CertFile and KeyFile name PEM files and are consumed
// only by ConnectNATS; New borrows an existing connection and never dials.
type NATSOptions struct {
	CAFile, CertFile, KeyFile string
	// App identifies the trust group and determines the reply inbox prefix.
	App string
	// Subject is the request prefix (default confhub.client.v1.get). The SDK
	// appends App as the final subject token.
	Subject string
	// PollInterval defaults to 2 seconds and must be at least 100 milliseconds.
	PollInterval time.Duration
}

type natsTransport struct {
	conn        *nats.Conn
	app         string
	inboxPrefix string
	subject     string
	// digestSubject asks only for revisions, so a poll does not transfer content.
	digestSubject string
	// digestOff latches when the server has no digest responder (older server).
	digestOff bool
	// Fingerprint the leaf DER rather than the file path or PEM encoding.
	certFingerprint string
	pollInterval    time.Duration
}

// maxDigestKeys matches the server limit: keys past it need another request.
const maxDigestKeys = 64

// digestEntry is the metadata a poll compares; content is fetched only when it moves.
type digestEntry struct {
	Sequence int64  `json:"sequence"`
	Revision int64  `json:"revision"`
	ID       string `json:"id,omitempty"`
	Deleted  bool   `json:"deleted"`
}

// errDigestUnsupported lets a client fall back to per-key polling against a
// server that predates the digest subject.
var errDigestUnsupported = errors.New("confhub: server has no digest responder")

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

// normalizeNATSOptions validates the transport-independent NATS settings and
// applies defaults. ConnectNATS and New share it, so a borrowed connection is
// held to the same subject and interval rules as a freshly dialed one.
func normalizeNATSOptions(options NATSOptions) (NATSOptions, error) {
	if !natsAppPattern.MatchString(options.App) {
		return NATSOptions{}, fmt.Errorf("confhub: NATS app must be 1 to 64 letters, digits, underscores or hyphens")
	}
	if options.Subject == "" {
		options.Subject = defaultNATSSubject
	}
	if !literalNATSSubject(options.Subject) {
		return NATSOptions{}, fmt.Errorf("confhub: NATS subject must be at most %d bytes, use literal tokens (letters, digits, _ or -), and not start with _INBOX.", maxNATSSubjectBytes)
	}
	if options.PollInterval == 0 {
		options.PollInterval = 2 * time.Second
	}
	if options.PollInterval < 100*time.Millisecond {
		return NATSOptions{}, fmt.Errorf("confhub: NATS poll interval must be at least 100ms")
	}
	return options, nil
}

// natsInboxPrefix is the only reply prefix the broker-side responder accepts
// for an app, so every connection used with New must carry it.
func natsInboxPrefix(app string) string { return "_INBOX.confhub." + app }

// ConnectNATS dials the brokers with verified mutual TLS and the per-app reply
// inbox. The caller owns the returned connection and must share it: one
// connection per App, handed to New through Options.Conn. ConfHub never dials
// on its own, so a process decides how many connections it needs.
func ConnectNATS(ctx context.Context, addresses []string, timeout time.Duration, options NATSOptions) (*nats.Conn, error) {
	options, err := normalizeNATSOptions(options)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("confhub: at least one NATS address is required")
	}
	normalized := make([]string, 0, len(addresses))
	for _, address := range addresses {
		value, err := natsAddress(address)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, value)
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
	for _, address := range normalized {
		u, _ := url.Parse(address)
		dialer.allowed[u.Host] = true
	}
	conn, err := nats.Connect(strings.Join(normalized, ","), nats.Secure(tlsConfig),
		nats.SetCustomDialer(dialer), nats.SkipHostLookup(), nats.Timeout(timeout),
		nats.MaxReconnects(-1), nats.RetryOnFailedConnect(true), nats.ReconnectBufSize(-1),
		nats.CustomInboxPrefix(natsInboxPrefix(options.App)), nats.Name("confhub."+options.App))
	if err != nil {
		return nil, fmt.Errorf("confhub: connect NATS: %w", err)
	}
	return conn, nil
}

// newNATSTransport wraps a caller-owned connection. It never dials and never
// closes: the owner decides the lifetime and ConfHub only borrows.
func newNATSTransport(conn *nats.Conn, options NATSOptions) (*natsTransport, error) {
	if conn == nil {
		return nil, fmt.Errorf("confhub: NATS transport requires Options.Conn")
	}
	if conn.IsClosed() {
		return nil, fmt.Errorf("confhub: NATS connection is closed")
	}
	options, err := normalizeNATSOptions(options)
	if err != nil {
		return nil, err
	}
	inboxPrefix := natsInboxPrefix(options.App)
	if conn.Opts.InboxPrefix != inboxPrefix {
		return nil, fmt.Errorf("confhub: NATS connection inbox prefix must be %q; connect with ConnectNATS or nats.CustomInboxPrefix", inboxPrefix)
	}
	var fingerprint string
	if tlsOptions := conn.Opts.TLSConfig; tlsOptions != nil && len(tlsOptions.Certificates) > 0 && len(tlsOptions.Certificates[0].Certificate) > 0 {
		fingerprint = digest(tlsOptions.Certificates[0].Certificate[0])
	}
	return &natsTransport{
		conn: conn, app: options.App, inboxPrefix: inboxPrefix, subject: options.Subject + "." + options.App,
		digestSubject:   options.Subject + ".digest." + options.App,
		certFingerprint: fingerprint, pollInterval: options.PollInterval,
	}, nil
}

// Broker denials can be asynchronous: a NATS Request may time out after the
// broker records a permission error. A known denial must not open the cache.
func natsDenial(err error) error {
	switch {
	case errors.Is(err, nats.ErrPermissionViolation):
		return ErrForbidden
	case errors.Is(err, nats.ErrAuthorization), errors.Is(err, nats.ErrAuthExpired),
		errors.Is(err, nats.ErrAuthRevoked), errors.Is(err, nats.ErrAccountAuthExpired):
		return ErrUnauthorized
	default:
		return nil
	}
}

func (t *natsTransport) get(ctx context.Context, key Key, tags string) (Snapshot, error) {
	request, err := json.Marshal(struct {
		Key  Key             `json:"key"`
		Tags json.RawMessage `json:"tags"`
	}{key, json.RawMessage(tags)})
	if err != nil {
		return Snapshot{}, ErrBadRequest
	}
	if len(request) > maxNATSRequestBytes {
		return Snapshot{}, ErrTooLarge
	}
	if limit := t.conn.MaxPayload(); limit > 0 && int64(len(request)) > limit {
		return Snapshot{}, ErrTooLarge
	}
	if ctx.Err() != nil || !t.conn.IsConnected() {
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return Snapshot{}, denial
		}
		return Snapshot{}, ErrUnavailable
	}
	msg, err := t.conn.RequestWithContext(ctx, t.subject, request)
	if errors.Is(err, nats.ErrMaxPayload) {
		return Snapshot{}, ErrTooLarge
	}
	if err != nil {
		if denial := natsDenial(err); denial != nil {
			return Snapshot{}, denial
		}
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return Snapshot{}, denial
		}
		return Snapshot{}, ErrUnavailable
	}
	return decodeNATSReply(key, msg.Data, t.conn.MaxPayload())
}

// The broker's negotiated max_payload is the only reply-size policy.
func decodeNATSReply(key Key, data []byte, limit int64) (Snapshot, error) {
	if limit > 0 && int64(len(data)) > limit {
		return Snapshot{}, ErrTooLarge
	}
	var reply struct {
		Status   string          `json:"status"`
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if json.Unmarshal(data, &reply) != nil {
		return Snapshot{}, ErrUnavailable
	}
	switch reply.Status {
	case "ok":
		var snapshot Snapshot
		if json.Unmarshal(reply.Snapshot, &snapshot) != nil || !snapshot.valid(key) {
			return Snapshot{}, ErrUnavailable
		}
		return snapshot, nil
	case "unauthorized":
		return Snapshot{}, ErrUnauthorized
	case "forbidden":
		return Snapshot{}, ErrForbidden
	case "too_large":
		return Snapshot{}, ErrTooLarge
	case "bad_request":
		return Snapshot{}, ErrBadRequest
	default: // Includes explicit "unavailable" and unrecognized statuses.
		return Snapshot{}, ErrUnavailable
	}
}

// digest asks for the revisions of up to maxDigestKeys keys at once: one small
// request per chunk instead of one full configuration per key.
func (t *natsTransport) digest(ctx context.Context, keys []Key, tags string) ([]digestEntry, error) {
	request, err := json.Marshal(struct {
		Keys []Key           `json:"keys"`
		Tags json.RawMessage `json:"tags,omitempty"`
	}{keys, json.RawMessage(tags)})
	if err != nil {
		return nil, ErrBadRequest
	}
	if len(request) > maxNATSRequestBytes {
		return nil, ErrTooLarge
	}
	if limit := t.conn.MaxPayload(); limit > 0 && int64(len(request)) > limit {
		return nil, ErrTooLarge
	}
	if ctx.Err() != nil || !t.conn.IsConnected() {
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	msg, err := t.conn.RequestWithContext(ctx, t.digestSubject, request)
	if errors.Is(err, nats.ErrNoResponders) {
		return nil, errDigestUnsupported
	}
	if errors.Is(err, nats.ErrMaxPayload) {
		return nil, ErrTooLarge
	}
	if err != nil {
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	return decodeDigestReply(keys, msg.Data, t.conn.MaxPayload())
}

func decodeDigestReply(keys []Key, data []byte, limit int64) ([]digestEntry, error) {
	if limit > 0 && int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	var reply struct {
		Status  string        `json:"status"`
		Entries []digestEntry `json:"entries"`
	}
	if json.Unmarshal(data, &reply) != nil {
		return nil, ErrUnavailable
	}
	switch reply.Status {
	case "ok":
		if len(reply.Entries) != len(keys) {
			return nil, ErrUnavailable
		}
		return reply.Entries, nil
	case "unauthorized":
		return nil, ErrUnauthorized
	case "forbidden":
		return nil, ErrForbidden
	case "too_large":
		return nil, ErrTooLarge
	case "bad_request":
		return nil, ErrBadRequest
	default:
		return nil, ErrUnavailable
	}
}

// pollNATS keeps every subscription fresh from one ticker. A tick asks for the
// revisions of all watched keys and reads only the ones that moved; a server
// without the digest subject latches back to per-key reads.
func (c *Client) pollNATS() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.nats.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.refreshSubscriptions()
		}
	}
}

func (c *Client) activeSubscriptions() map[Key]*subscription {
	c.mu.Lock()
	defer c.mu.Unlock()
	active := make(map[Key]*subscription, len(c.subscriptions))
	for key, sub := range c.subscriptions {
		if sub.ctx.Err() == nil {
			active[key] = sub
		}
	}
	return active
}

func (c *Client) refreshSubscriptions() {
	subs := c.activeSubscriptions()
	if len(subs) == 0 {
		return
	}
	if !c.nats.digestOff {
		keys := make([]Key, 0, len(subs))
		for key := range subs {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].Namespace != keys[j].Namespace {
				return keys[i].Namespace < keys[j].Namespace
			}
			if keys[i].Group != keys[j].Group {
				return keys[i].Group < keys[j].Group
			}
			return keys[i].Name < keys[j].Name
		})
		for start := 0; start < len(keys) && !c.nats.digestOff; start += maxDigestKeys {
			end := start + maxDigestKeys
			if end > len(keys) {
				end = len(keys)
			}
			chunk := keys[start:end]
			entries, err := c.nats.digest(c.ctx, chunk, c.tags)
			switch {
			case errors.Is(err, errDigestUnsupported), errors.Is(err, ErrForbidden), errors.Is(err, ErrUnauthorized), errors.Is(err, ErrBadRequest):
				// A broker ACL that predates the subject denies the publish or the
				// answer; per-key reads still work, so fall back instead of losing
				// the subscription.
				c.nats.digestOff = true
			case err != nil:
				if !errors.Is(err, ErrUnavailable) && c.ctx.Err() == nil {
					c.report(err)
				}
			default:
				for i, key := range chunk {
					if c.stale(key, entries[i]) {
						c.refreshOne(key)
					}
				}
			}
		}
		if !c.nats.digestOff {
			return
		}
	}
	for key := range subs {
		c.refreshOne(key)
	}
}

// stale reports whether the server revision differs from what this client holds.
func (c *Client) stale(key Key, entry digestEntry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[key]
	if !ok {
		return true
	}
	return record.Sequence != entry.Sequence || record.Revision != entry.Revision || record.ID != entry.ID || record.Deleted != entry.Deleted
}

func (c *Client) refreshOne(key Key) {
	c.mu.Lock()
	sub := c.subscriptions[key]
	c.mu.Unlock()
	if sub == nil {
		return
	}
	value, err := c.Get(sub.ctx, key)
	if err != nil && err != ErrNotFound {
		if !errors.Is(err, ErrUnavailable) && sub.ctx.Err() == nil && c.ctx.Err() == nil {
			c.report(err)
		}
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.subscriptions[key] != sub || sub.ctx.Err() != nil || c.ctx.Err() != nil {
		return
	}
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
