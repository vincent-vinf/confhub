package confhub

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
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
	defaultNATSSubject  = "confhub.client.v2"
	maxNATSRequestBytes = 256 << 10
	maxNATSSubjectBytes = 128
	// requestToken separates reads from any future write channel and is the
	// token the broker ACL grants to a configuration group.
	requestToken = "read"
)

var (
	// A namespace or group has to survive as exactly one subject token.
	natsKeyToken       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	natsSubjectPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

// NATSOptions configures verified mutual TLS and polling for the NATS transport.
// CAFile, CertFile and KeyFile name PEM files and are consumed only by
// ConnectNATS; New borrows an existing connection and never dials.
type NATSOptions struct {
	CAFile, CertFile, KeyFile string
	// Subject is the request prefix shared with the site, for example
	// "confhub.client.v2.edge-01". A read appends read.<namespace>.<group>, so
	// the broker decides which groups this identity may ask for.
	Subject string
	// PollInterval defaults to 2 seconds and must be at least 100 milliseconds.
	PollInterval time.Duration
}

type natsTransport struct {
	conn *nats.Conn
	// subject is the request prefix; every read builds its own group subject.
	subject string
	// replyPrefix is the same prefix with confhub.client swapped for
	// confhub.reply, so replies stay inside the site's reply space.
	replyPrefix string
	// digestOff latches when the server has no digest responder.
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
	if options.Subject == "" {
		options.Subject = defaultNATSSubject
	}
	if !literalNATSSubject(options.Subject) {
		return NATSOptions{}, fmt.Errorf("confhub: NATS subject must be at most %d bytes, use literal tokens (letters, digits, _ or -), and not start with _INBOX.", maxNATSSubjectBytes)
	}
	if !strings.HasPrefix(options.Subject, "confhub.client") {
		return NATSOptions{}, fmt.Errorf(`confhub: NATS subject must start with "confhub.client"`)
	}
	if options.PollInterval == 0 {
		options.PollInterval = 2 * time.Second
	}
	if options.PollInterval < 100*time.Millisecond {
		return NATSOptions{}, fmt.Errorf("confhub: NATS poll interval must be at least 100ms")
	}
	return options, nil
}

// replyPrefixFor mirrors the server: confhub.client.<rest> is answered on
// confhub.reply.<rest>, which keeps each site's replies in its own space.
func replyPrefixFor(subject string) string {
	rest, _ := strings.CutPrefix(subject, "confhub.client")
	return "confhub.reply" + rest
}

// keyToken reports whether a namespace or group can travel as one subject token.
func keyToken(value string) bool { return natsKeyToken.MatchString(value) }

// nonce returns a reply token that is unique per request and needs no escaping.
func nonce() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// A duplicate reply subject only collapses concurrent requests; the
		// caller still sees either answer, never another key's content.
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(raw[:])
}

// ConnectNATS dials the brokers with verified mutual TLS. The caller owns the
// returned connection and must share it: one connection per identity, handed to
// New through Options.Conn. ConfHub never dials on its own, so a process decides
// how many connections it needs.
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
		nats.Name("confhub"))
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
	var fingerprint string
	if tlsOptions := conn.Opts.TLSConfig; tlsOptions != nil && len(tlsOptions.Certificates) > 0 && len(tlsOptions.Certificates[0].Certificate) > 0 {
		fingerprint = digest(tlsOptions.Certificates[0].Certificate[0])
	}
	return &natsTransport{
		conn: conn, subject: options.Subject, replyPrefix: replyPrefixFor(options.Subject),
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
	payload, err := json.Marshal(struct {
		Op     string          `json:"op"`
		DataID string          `json:"data_id"`
		Tags   json.RawMessage `json:"tags,omitempty"`
	}{"get", key.Name, json.RawMessage(tags)})
	if err != nil {
		return Snapshot{}, ErrBadRequest
	}
	data, err := t.request(ctx, key, payload)
	if err != nil {
		return Snapshot{}, err
	}
	return decodeNATSReply(key, data, t.conn.MaxPayload())
}

// request publishes one read on the subject of the key's namespace and group and
// waits on a reply subject inside the same group. The broker decides whether this
// identity may use either side.
func (t *natsTransport) request(ctx context.Context, key Key, payload []byte) ([]byte, error) {
	if !keyToken(key.Namespace) || !keyToken(key.Group) {
		return nil, ErrBadRequest
	}
	if len(payload) > maxNATSRequestBytes {
		return nil, ErrTooLarge
	}
	if limit := t.conn.MaxPayload(); limit > 0 && int64(len(payload)) > limit {
		return nil, ErrTooLarge
	}
	if ctx.Err() != nil || !t.conn.IsConnected() {
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	subject := t.subject + "." + requestToken + "." + key.Namespace + "." + key.Group
	reply := t.replyPrefix + "." + requestToken + "." + key.Namespace + "." + key.Group + "." + nonce()
	sub, err := t.conn.SubscribeSync(reply)
	if err != nil {
		// A denied reply subject is an authorization answer, not an outage.
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := t.conn.PublishRequest(subject, reply, payload); err != nil {
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	if err := t.conn.FlushWithContext(ctx); err != nil {
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	msg, err := sub.NextMsgWithContext(ctx)
	if err != nil {
		if errors.Is(err, nats.ErrMaxPayload) {
			return nil, ErrTooLarge
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		if denial := natsDenial(t.conn.LastError()); denial != nil {
			return nil, denial
		}
		return nil, ErrUnavailable
	}
	return msg.Data, nil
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

// digest asks for the revisions of up to maxDigestKeys keys of one group: one
// small request per chunk instead of one full configuration per key. Every key
// travels on the same group subject, so the same ACL answers both operations.
func (t *natsTransport) digest(ctx context.Context, namespace, group string, names []string, tags string) ([]digestEntry, error) {
	payload, err := json.Marshal(struct {
		Op      string          `json:"op"`
		DataIDs []string        `json:"data_ids"`
		Tags    json.RawMessage `json:"tags,omitempty"`
	}{"digest", names, json.RawMessage(tags)})
	if err != nil {
		return nil, ErrBadRequest
	}
	key := Key{Namespace: namespace, Group: group}
	data, err := t.request(ctx, key, payload)
	if err != nil {
		return nil, err
	}
	return decodeDigestReply(names, data, t.conn.MaxPayload())
}

func decodeDigestReply(names []string, data []byte, limit int64) ([]digestEntry, error) {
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
		if len(reply.Entries) != len(names) {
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
		// One digest request per group: the broker decides per group, and a
		// request may not span two of them.
		groups := map[[2]string][]Key{}
		for key := range subs {
			id := [2]string{key.Namespace, key.Group}
			groups[id] = append(groups[id], key)
		}
		order := make([][2]string, 0, len(groups))
		for id := range groups {
			order = append(order, id)
		}
		sort.Slice(order, func(i, j int) bool {
			if order[i][0] != order[j][0] {
				return order[i][0] < order[j][0]
			}
			return order[i][1] < order[j][1]
		})
		for _, id := range order {
			keys := groups[id]
			sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
			for start := 0; start < len(keys) && !c.nats.digestOff; start += maxDigestKeys {
				end := start + maxDigestKeys
				if end > len(keys) {
					end = len(keys)
				}
				chunk := keys[start:end]
				names := make([]string, 0, len(chunk))
				for _, key := range chunk {
					names = append(names, key.Name)
				}
				// nats.go refuses to flush a context without a deadline, and the
				// client context lives as long as the process. Bound the poll so a
				// silent broker fails this round instead of stalling the watcher.
				pollCtx, cancel := context.WithTimeout(c.ctx, c.timeout)
				entries, err := c.nats.digest(pollCtx, id[0], id[1], names, c.tags)
				cancel()
				switch {
				case errors.Is(err, errDigestUnsupported), errors.Is(err, ErrBadRequest):
					// The server predates the digest operation. Both operations travel on
					// the same subject, so a group that is denied here is denied for a
					// full read too; only an unknown operation is worth falling back on.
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
