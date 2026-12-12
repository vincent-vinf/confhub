package confhub

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// NATSOptions configures optional authentication, TLS, and polling for NATS.
// New borrows a connection established by ConnectNATS; dial settings belong to ConnectNATS.
type NATSOptions struct {
	// User and Password are an optional pair, independent of TLS.
	User, Password string
	// CAFile enables TLS and trusts the specified PEM roots instead of system roots.
	CAFile string
	// CertFile and KeyFile are an optional PEM pair for mutual TLS. They also enable TLS.
	CertFile, KeyFile string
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
	digestOff       bool
	username        string
	secure          bool
	certFingerprint string
	addresses       []string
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
	if err != nil || (!strings.HasPrefix(address, "nats://") && !strings.HasPrefix(address, "tls://")) ||
		u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || strings.ContainsAny(address, ",?#\\") || strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("confhub: invalid NATS nats:// or tls:// address")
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

// Only explicitly configured brokers can receive the password. Preserve the
// caller's context through the initial handshake, not for the connection's lifetime.
type natsDialer struct {
	ctx       context.Context
	ready     atomic.Bool
	initialMu sync.Mutex
	initial   net.Conn
	addresses []string
	allowed   map[string]bool
	options   NATSOptions
	tlsConfig *tls.Config
	netDialer net.Dialer
}

func (d *natsDialer) Dial(network, address string) (net.Conn, error) {
	if !d.allowed[address] {
		return nil, fmt.Errorf("confhub: NATS broker is not explicitly configured")
	}
	ctx := context.Background()
	if !d.ready.Load() {
		ctx = d.ctx
	}
	conn, err := d.netDialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	d.initialMu.Lock()
	if !d.ready.Load() {
		if err := d.ctx.Err(); err != nil {
			d.initialMu.Unlock()
			_ = conn.Close()
			return nil, err
		}
		d.initial = conn
	}
	d.initialMu.Unlock()
	var config *tls.Config
	if d.tlsConfig != nil {
		config = d.tlsConfig.Clone()
		config.ServerName, _, _ = net.SplitHostPort(address)
	}
	return &guardedNATSConn{Conn: conn, user: d.options.User, password: d.options.Password, tlsConfig: config}, nil
}

// Close the raw socket to interrupt any initial INFO, TLS or CONNECT/PONG I/O.
func (d *natsDialer) cancelInitial() {
	d.initialMu.Lock()
	defer d.initialMu.Unlock()
	if d.initial != nil {
		_ = d.initial.Close()
	}
}

func (d *natsDialer) finishInitial(connected bool) error {
	d.initialMu.Lock()
	defer d.initialMu.Unlock()
	d.initial = nil
	err := d.ctx.Err()
	if err == nil && connected {
		d.ready.Store(true)
	}
	return err
}

// The guard negotiates TLS itself so the same CONNECT identity check applies
// before writing to either a plaintext or encrypted connection.
func (*natsDialer) SkipTLSHandshake() bool { return true }

type guardedNATSConn struct {
	net.Conn
	reader      io.Reader
	user        string
	password    string
	tlsConfig   *tls.Config
	connectSent bool
}

var errNATSListener = errors.New("confhub: NATS listener does not match configured TLS mode")

// bufferedNATSConn preserves any data already read past the server's INFO.
type bufferedNATSConn struct {
	net.Conn
	io.Reader
}

func (c bufferedNATSConn) Read(p []byte) (int, error) { return c.Reader.Read(p) }

func (c *guardedNATSConn) Read(p []byte) (n int, err error) {
	if c.reader == nil {
		// nats.go can redial after an initialization error without closing
		// the old socket. A rejected greeting or TLS handshake owns cleanup.
		defer func() {
			if err != nil {
				_ = c.Conn.Close()
			}
		}()
		reader := bufio.NewReaderSize(c.Conn, 64<<10)
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		var info struct {
			TLSRequired  bool `json:"tls_required"`
			TLSAvailable bool `json:"tls_available"`
		}
		data, ok := bytes.CutPrefix(line, []byte("INFO "))
		if !ok || json.Unmarshal(data, &info) != nil {
			return 0, errNATSListener
		}
		initialInfo := bytes.Clone(line)
		var stream io.Reader = reader
		if c.tlsConfig != nil {
			if !info.TLSRequired && !info.TLSAvailable {
				return 0, errNATSListener
			}
			secure := tls.Client(bufferedNATSConn{c.Conn, reader}, c.tlsConfig)
			if err := secure.Handshake(); err != nil {
				return 0, err
			}
			c.Conn, stream = secure, secure
		} else if info.TLSRequired {
			return 0, errNATSListener
		}
		c.reader = io.MultiReader(bytes.NewReader(initialInfo), stream)
	}
	return c.reader.Read(p)
}

func (c *guardedNATSConn) Write(p []byte) (int, error) {
	if !c.connectSent {
		// nats.go prioritizes URL userinfo over UserInfo options, even on a
		// server learned from INFO. Enforce the originally configured identity
		// on the first CONNECT frame, before any credentials are sent.
		line, _, complete := bytes.Cut(p, []byte("\r\n"))
		data, ok := bytes.CutPrefix(line, []byte("CONNECT "))
		var auth struct {
			User     string `json:"user"`
			Password string `json:"pass"`
			Token    string `json:"auth_token"`
		}
		if !complete || !ok || json.Unmarshal(data, &auth) != nil || auth.User != c.user || auth.Password != c.password || auth.Token != "" {
			_ = c.Conn.Close()
			return 0, ErrUnauthorized
		}
		c.connectSent = true
	}
	return c.Conn.Write(p)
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

// natsTLSSettings uses the system roots unless a custom CA is supplied. TLS
// materials apply to the whole broker list; without them, schemes must agree.
func natsTLSSettings(addresses []string, options NATSOptions) (*tls.Config, error) {
	if (options.CertFile == "") != (options.KeyFile == "") {
		return nil, fmt.Errorf("confhub: NATS CertFile and KeyFile must be supplied together")
	}
	explicit := options.CAFile != "" || options.CertFile != ""
	secure := explicit || strings.HasPrefix(addresses[0], "tls://")
	if !explicit {
		for _, address := range addresses {
			if strings.HasPrefix(address, "tls://") != secure {
				return nil, fmt.Errorf("confhub: NATS broker addresses must use one TLS mode per connection")
			}
		}
	}
	if !secure {
		return nil, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if options.CAFile != "" {
		data, err := os.ReadFile(options.CAFile)
		config.RootCAs = x509.NewCertPool()
		if err != nil || !config.RootCAs.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("confhub: unable to load NATS CAFile")
		}
	}
	if options.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(options.CertFile, options.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("confhub: unable to load NATS client certificate and key")
		}
		config.Certificates = []tls.Certificate{cert}
	}
	return config, nil
}

// ConnectNATS connects synchronously to a broker over the selected TLS mode. The caller owns the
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
	if (options.User == "") != (options.Password == "") || (options.User != "" && strings.TrimSpace(options.User) == "") {
		return nil, fmt.Errorf("confhub: NATS User and Password must be supplied together")
	}
	tlsConfig, err := natsTLSSettings(normalized, options)
	if err != nil {
		return nil, err
	}
	if timeout < 0 {
		return nil, fmt.Errorf("confhub: NATS timeout must be positive")
	}
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	sort.Strings(normalized)
	normalized = slices.Compact(normalized)
	dialer := &natsDialer{
		ctx: ctx, addresses: normalized, allowed: make(map[string]bool), netDialer: net.Dialer{Timeout: timeout},
		options: options, tlsConfig: tlsConfig,
	}
	for _, address := range normalized {
		u, _ := url.Parse(address)
		dialer.allowed[u.Host] = true
	}
	connectOptions := []nats.Option{nats.UserInfo(options.User, options.Password),
		nats.SetCustomDialer(dialer), nats.SkipHostLookup(), nats.Timeout(timeout),
		nats.MaxReconnects(-1), nats.ReconnectBufSize(-1), nats.Name("confhub"),
		// Keep errors available through LastError without nats.go logging
		// unsolicited broker messages to stderr.
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}),
	}
	if tlsConfig != nil {
		connectOptions = append(connectOptions, nats.Secure(tlsConfig))
	}
	stopCancel := context.AfterFunc(ctx, dialer.cancelInitial)
	defer stopCancel()
	conn, err := nats.Connect(strings.Join(normalized, ","), connectOptions...)
	if contextErr := dialer.finishInitial(err == nil); contextErr != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, contextErr
	}
	if err != nil {
		// Never relay a broker's free-form handshake error to the caller.
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		if errors.Is(err, errNATSListener) {
			return nil, errNATSListener
		}
		return nil, fmt.Errorf("confhub: connect NATS: %w", ErrUnavailable)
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
	dialer, ok := conn.Opts.CustomDialer.(*natsDialer)
	if !ok || !dialer.ready.Load() {
		return nil, fmt.Errorf("confhub: Options.Conn must be created with ConnectNATS")
	}
	dialOptions := dialer.options
	if (options.User != "" || options.Password != "") && (options.User != dialOptions.User || options.Password != dialOptions.Password) {
		return nil, fmt.Errorf("confhub: NATS credentials must match Options.Conn")
	}
	if (options.CAFile != "" || options.CertFile != "" || options.KeyFile != "") &&
		(options.CAFile != dialOptions.CAFile || options.CertFile != dialOptions.CertFile || options.KeyFile != dialOptions.KeyFile) {
		return nil, fmt.Errorf("confhub: NATS TLS settings must match Options.Conn")
	}
	var fingerprint string
	if dialer.tlsConfig != nil && len(dialer.tlsConfig.Certificates) != 0 {
		fingerprint = digest(dialer.tlsConfig.Certificates[0].Certificate[0])
	}
	return &natsTransport{
		conn: conn, subject: options.Subject, replyPrefix: replyPrefixFor(options.Subject),
		username: dialOptions.User, secure: dialer.tlsConfig != nil, certFingerprint: fingerprint,
		addresses: dialer.addresses, pollInterval: options.PollInterval,
	}, nil
}

// Broker denials can arrive asynchronously on a shared connection.
func natsDenial(err error) error {
	switch {
	case errors.Is(err, nats.ErrPermissionViolation):
		return ErrForbidden
	case errors.Is(err, ErrUnauthorized), errors.Is(err, nats.ErrAuthorization), errors.Is(err, nats.ErrAuthExpired),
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
		if natsDenial(t.conn.LastError()) == ErrUnauthorized {
			return nil, ErrUnauthorized
		}
		return nil, ErrUnavailable
	}
	subject := t.subject + "." + requestToken + "." + key.Namespace + "." + key.Group
	reply := t.replyPrefix + "." + requestToken + "." + key.Namespace + "." + key.Group + "." + nonce()
	priorError := t.conn.LastError()
	denied := func() error {
		err := t.conn.LastError()
		switch natsDenial(err) {
		case ErrUnauthorized:
			if !t.conn.IsConnected() || err != priorError {
				return ErrUnauthorized
			}
		case ErrForbidden:
			// Shared connections can report a denial for another operation.
			if err != priorError && (strings.Contains(err.Error(), `"`+subject+`"`) || strings.Contains(err.Error(), `"`+reply+`"`)) {
				return ErrForbidden
			}
		}
		return nil
	}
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
	flushErr := t.conn.FlushWithContext(ctx)
	if denial := denied(); denial != nil {
		return nil, denial
	}
	if flushErr != nil {
		if denial := natsDenial(flushErr); denial != nil {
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
		if denial := natsDenial(err); denial != nil {
			return nil, denial
		}
		if denial := denied(); denial != nil {
			return nil, denial
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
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
