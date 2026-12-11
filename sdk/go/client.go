package confhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nats-io/nats.go"
)

type Options struct {
	// Addresses lists HTTP endpoints. In NATS mode omit it, or pass the same
	// broker addresses as ConnectNATS; the connection determines cache identity.
	Addresses []string
	Tags      map[string]string
	Timeout   time.Duration
	// Account is accepted as an alias for Username. When both are set, they
	// must be identical. These HTTP credentials use the same account and
	// grants as the management console and cannot be used with NATS.
	Account  string
	Username string
	Password string
	// CacheDir enables private, atomic disk snapshots. Empty disables persistence.
	// NATS writes only live responses and does not use disk snapshots as fallback.
	CacheDir string
	// NATS selects NATS instead of HTTP and WebSocket. It only describes the
	// transport settings (site subject prefix, poll interval); the connection
	// itself is borrowed through Conn.
	NATS *NATSOptions
	// Conn is a caller-owned NATS connection created with ConnectNATS. The client
	// never dials or closes it, so one connection per broker identity can serve
	// multiple clients in a process. Requires NATS. The broker's ACL for the
	// authenticated user decides which configuration groups the client may read.
	Conn *nats.Conn
}

type Client struct {
	addresses      []string
	tags           string
	timeout        time.Duration
	http           *http.Client
	ownedTransport *http.Transport
	nats           *natsTransport
	mu             sync.Mutex
	closed         bool
	ctx            context.Context
	cancel         context.CancelFunc
	records        map[Key]Snapshot
	cachePath      string
	errors         chan error
	subscriptions  map[Key]*subscription
	conn           *websocket.Conn
	generation     uint64
	wake           chan struct{}
	wg             sync.WaitGroup
	closeOnce      sync.Once
	done           chan struct{}
	credentials    *clientCredentials
	auth           clientAuth
}

func New(options Options) (*Client, error) {
	if options.Timeout < 0 {
		return nil, fmt.Errorf("confhub: timeout must be positive")
	}
	if options.NATS == nil && options.Conn != nil {
		return nil, fmt.Errorf("confhub: Options.Conn requires Options.NATS")
	}
	if options.NATS != nil {
		if options.Account != "" || options.Username != "" || options.Password != "" {
			return nil, fmt.Errorf("confhub: account credentials cannot be combined with NATS")
		}
		// ConfHub never opens its own connection: callers decide how many a
		// process needs, and every client borrows the one they pass in.
		if options.Conn == nil {
			return nil, fmt.Errorf("confhub: NATS transport requires Options.Conn; create one with ConnectNATS and share it")
		}
		if _, err := normalizeNATSOptions(*options.NATS); err != nil {
			return nil, err
		}
	}
	if options.Timeout == 0 {
		options.Timeout = 2 * time.Second
	}
	username := options.Username
	if username == "" {
		username = options.Account
	}
	if options.Account != "" && options.Username != "" && options.Account != options.Username {
		return nil, fmt.Errorf("confhub: account and username must match")
	}
	if (username == "") != (options.Password == "") {
		return nil, fmt.Errorf("confhub: username and password must be provided together")
	}
	addresses := make([]string, 0, len(options.Addresses))
	for _, address := range options.Addresses {
		if options.NATS != nil {
			address, err := natsAddress(address)
			if err != nil {
				return nil, err
			}
			addresses = append(addresses, address)
			continue
		}
		parsed, err := url.Parse(address)
		if err == nil && (parsed.Scheme == "tls" || parsed.Scheme == "nats") {
			return nil, fmt.Errorf("confhub: NATS broker addresses require Options.NATS and explicit nats:// URLs")
		}
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("confhub: invalid server address")
		}
		addresses = append(addresses, strings.TrimRight(parsed.String(), "/"))
	}
	if len(addresses) == 0 && options.NATS == nil {
		return nil, fmt.Errorf("confhub: at least one server address is required")
	}
	tags := map[string]string{}
	hostname, _ := os.Hostname()
	tags["sys.hostname"] = hostname
	tags["sys.ip"] = localIP()
	for key, value := range options.Tags {
		tags[key] = value
	}
	if len(tags) > 64 {
		return nil, fmt.Errorf("confhub: too many tags")
	}
	for key, value := range tags {
		if key == "" || len(key) > 128 || len(value) > 512 {
			return nil, fmt.Errorf("confhub: invalid tag")
		}
	}
	raw, _ := json.Marshal(tags)
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{tags: string(raw), timeout: options.Timeout, ctx: ctx, cancel: cancel, records: map[Key]Snapshot{}, errors: make(chan error, 1), subscriptions: map[Key]*subscription{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if username != "" {
		client.credentials = &clientCredentials{username: username, password: options.Password}
	}
	if options.NATS != nil {
		transport, err := newNATSTransport(options.Conn, *options.NATS)
		if err != nil {
			cancel()
			return nil, err
		}
		client.nats = transport
		sort.Strings(addresses)
		if len(addresses) != 0 && !slices.Equal(slices.Compact(addresses), transport.addresses) {
			cancel()
			return nil, fmt.Errorf("confhub: NATS Addresses must match Options.Conn")
		}
		addresses = transport.addresses
	} else {
		transport := http.DefaultTransport
		if standard, ok := transport.(*http.Transport); ok {
			client.ownedTransport = standard.Clone()
			transport = client.ownedTransport
		}
		client.http = &http.Client{Transport: transport}
	}
	client.addresses = addresses
	if err := client.initCache(options.CacheDir); err != nil {
		cancel()
		return nil, err
	}
	if client.nats == nil {
		client.wg.Add(1)
		go func() { defer client.wg.Done(); client.watch() }()
	} else {
		// One refresh loop per client keeps every subscription current.
		client.wg.Add(1)
		go client.pollNATS()
	}
	return client, nil
}

func localIP() string {
	addresses, _ := net.InterfaceAddrs()
	for _, address := range addresses {
		if value, ok := address.(*net.IPNet); ok && !value.IP.IsLoopback() && value.IP.To4() != nil {
			return value.IP.String()
		}
	}
	return "127.0.0.1"
}

func (c *Client) endpoint(address, path string, key *Key) string {
	query := url.Values{"tags": {c.tags}}
	if key != nil {
		query.Set("namespace", key.Namespace)
		query.Set("group", key.Group)
		query.Set("name", key.Name)
	}
	return address + path + "?" + query.Encode()
}

func (c *Client) Get(ctx context.Context, key Key) (Snapshot, error) {
	key, err := key.normalized()
	if err != nil {
		return Snapshot{}, err
	}
	if err = ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	c.mu.Lock()
	closed := c.closed || c.ctx.Err() != nil
	c.mu.Unlock()
	if closed {
		return Snapshot{}, ErrClosed
	}
	operation, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	var snapshot Snapshot
	if c.nats != nil {
		requestCtx, finish := context.WithTimeout(operation, c.timeout)
		snapshot, err = c.nats.get(requestCtx, key, c.tags)
		finish()
		if err != nil {
			if ctx.Err() != nil {
				return Snapshot{}, ctx.Err()
			}
			if c.ctx.Err() != nil {
				return Snapshot{}, ErrClosed
			}
			// No live reply means we cannot confirm this user still has access.
			if errors.Is(err, context.DeadlineExceeded) {
				return Snapshot{}, ErrUnavailable
			}
			return Snapshot{}, err
		}
	} else {
		var ok bool
		snapshot, ok, err = c.getHTTP(operation, key)
		if errors.Is(err, ErrUnavailable) {
			return c.cached(key)
		}
		if err != nil {
			return Snapshot{}, err
		}
		if !ok {
			return c.cached(key)
		}
	}
	if err = ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if c.ctx.Err() != nil {
		return Snapshot{}, ErrClosed
	}
	c.mu.Lock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.Unlock()
		return Snapshot{}, ErrClosed
	}
	snapshot = c.applyLocked(snapshot)
	c.mu.Unlock()
	if snapshot.Deleted {
		return snapshot, ErrNotFound
	}
	return snapshot, nil
}

func (c *Client) getHTTP(operation context.Context, key Key) (Snapshot, bool, error) {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.bearer(operation)
		if err != nil {
			return Snapshot{}, false, err
		}
		unauthorized := false
		for _, address := range c.addresses {
			requestCtx, finish := context.WithTimeout(operation, c.timeout)
			request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, c.endpoint(address, "/api/client/config", &key), nil)
			if err == nil && token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			var response *http.Response
			if err == nil {
				response, err = c.http.Do(request)
			}
			if err != nil {
				finish()
				continue
			}
			if response.StatusCode == http.StatusUnauthorized {
				response.Body.Close()
				finish()
				unauthorized = true
				break
			}
			if response.StatusCode == http.StatusForbidden {
				response.Body.Close()
				finish()
				return Snapshot{}, false, ErrForbidden
			}
			var snapshot Snapshot
			decodeErr := json.NewDecoder(io.LimitReader(response.Body, maxWireBytes)).Decode(&snapshot)
			response.Body.Close()
			finish()
			if decodeErr != nil || !snapshot.valid(key) || (response.StatusCode != 200 && response.StatusCode != 404) || (response.StatusCode == 404) != snapshot.Deleted {
				continue
			}
			return snapshot, true, nil
		}
		if unauthorized && c.credentials != nil && attempt == 0 {
			c.invalidate(token)
			continue
		}
		if unauthorized {
			return Snapshot{}, false, ErrUnauthorized
		}
		return Snapshot{}, false, nil
	}
	return Snapshot{}, false, ErrUnauthorized
}

// Errors reports asynchronous errors from watches, persistence, or callbacks.
// The channel is bounded, never blocks network receive, and stays open after Close.
func (c *Client) Errors() <-chan error { return c.errors }

func (c *Client) report(err error) {
	select {
	case c.errors <- err:
	default:
	}
}

// Stop requests shutdown without waiting for callbacks. It is safe to call
// from a callback; use Wait or Close elsewhere to wait for shutdown to finish.
func (c *Client) Stop() {
	c.closeOnce.Do(func() {
		c.cancel()
		go func() {
			c.mu.Lock()
			c.closed = true
			for key, sub := range c.subscriptions {
				sub.cancel()
				delete(c.subscriptions, key)
			}
			c.resetLocked()
			c.mu.Unlock()
			// The NATS connection is borrowed: the owner closes it, not us.
			if c.ownedTransport != nil {
				c.ownedTransport.CloseIdleConnections()
			}
			c.wg.Wait()
			close(c.done)
		}()
	})
}

// Wait waits for shutdown and all running callbacks to finish. It does not
// initiate shutdown. A callback must not wait for its own completion.
func (c *Client) Wait(ctx context.Context) error {
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close requests shutdown and waits for completion within ctx's lifetime.
// Call Stop instead when initiating shutdown from inside a callback.
func (c *Client) Close(ctx context.Context) error {
	c.Stop()
	return c.Wait(ctx)
}
