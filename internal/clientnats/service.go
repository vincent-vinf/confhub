// Package clientnats serves business configuration reads over NATS. It does
// not share a subject or a connection with cloud-edge replication.
package clientnats

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/vincent-vinf/confhub/internal/config"
)

const (
	DefaultSubject = "confhub.client.v1.get"
	// Replies are bounded only by the broker's negotiated max_payload.
	maxRequest    = 256 << 10 // permits a full set of JSON-escaped tags
	inboxBase     = "_INBOX.confhub."
	parallelReads = 8
	// A digest request stays small enough for one datagram and one worker slot.
	maxDigestKeys = 64
)

var (
	requestSubject = regexp.MustCompile(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)
	appToken       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// Native Go/Python requests append two literal tokens. The Go old request
	// style appends one; both are valid reply shapes under the app inbox.
	replySuffix = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)?$`)
	// ErrUnauthorized and ErrForbidden distinguish an unavailable identity or
	// a denied grant from temporary storage/transport failures.
	ErrUnauthorized = errors.New("client authentication required")
	ErrForbidden    = errors.New("configuration access denied")
)

type Options struct {
	URL, Subject              string
	CAFile, CertFile, KeyFile string
	// Accounts binds each broker-ACL-protected application token to a local
	// ConfHub user ID, encoded as a comma-separated list of app:UUID entries.
	Accounts string
}

// Resolve authorizes the configured user ID and returns its effective snapshot.
// A caller cannot select this user ID in the request body.
type Resolve func(context.Context, config.Key, map[string]string, string) (config.Effective, error)

type Service struct {
	servers, subject string
	tls              *tls.Config
	accounts         map[string]string
	connection       atomic.Pointer[nats.Conn]
}

func parseAccounts(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("business NATS requires client-nats-accounts (app:UUID[,app:UUID])")
	}
	accounts := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		app, user, _ := strings.Cut(strings.TrimSpace(entry), ":")
		id, err := uuid.Parse(user)
		if !appToken.MatchString(app) || err != nil || id == uuid.Nil || id.String() != user {
			return nil, errors.New("invalid business NATS account binding; expected app:UUID")
		}
		if _, duplicate := accounts[app]; duplicate {
			return nil, fmt.Errorf("duplicate business NATS account binding for %q", app)
		}
		accounts[app] = user
	}
	return accounts, nil
}

func replyApp(subject, prefix, reply string) (string, bool) {
	app, ok := strings.CutPrefix(subject, prefix)
	if !ok || !appToken.MatchString(app) || len(reply) > 192 {
		return "", false
	}
	suffix, ok := strings.CutPrefix(reply, inboxBase+app+".")
	return app, ok && replySuffix.MatchString(suffix)
}

func New(o Options) (*Service, error) {
	if !requestSubject.MatchString(o.Subject) || len(o.Subject) > 128 || strings.HasPrefix(o.Subject, "_INBOX.") {
		return nil, errors.New("invalid business NATS request subject")
	}
	var servers []string
	for _, address := range strings.Split(o.URL, ",") {
		u, err := url.Parse(strings.TrimSpace(address))
		if err != nil || u.Scheme != "tls" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(address, "#") || (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
			return nil, errors.New("business NATS URL must use tls:// without credentials, path or query")
		}
		port := u.Port()
		if port == "" {
			port = "4222"
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("invalid business NATS URL port")
		}
		servers = append(servers, "tls://"+net.JoinHostPort(u.Hostname(), port))
	}
	if o.CAFile == "" || o.CertFile == "" || o.KeyFile == "" {
		return nil, errors.New("business NATS requires a TLS CA, client certificate and client key")
	}
	accounts, err := parseAccounts(o.Accounts)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(o.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read business NATS CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("business NATS CA contains no PEM certificates")
	}
	identity, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load business NATS client identity: %w", err)
	}
	return &Service{servers: strings.Join(servers, ","), subject: o.Subject, accounts: accounts, tls: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{identity},
	}}, nil
}

func (s *Service) Ready() bool {
	conn := s.connection.Load()
	return conn != nil && conn.IsConnected()
}

func (s *Service) Run(ctx context.Context, resolve Resolve) {
	for ctx.Err() == nil {
		err := s.serve(ctx, resolve)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("business NATS responder unavailable; retrying", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *Service) serve(ctx context.Context, resolve Resolve) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := nats.Connect(s.servers, nats.Secure(s.tls), nats.NoReconnect(), nats.Timeout(2*time.Second),
		nats.PingInterval(5*time.Second), nats.MaxPingsOutstanding(2), nats.Name("confhub-client-config"), nats.PermissionErrOnSubscribe(true),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			// A denied reply must not take down the shared responder. A
			// denied queue subscription is returned by NextMsgWithContext.
			slog.Warn("business NATS asynchronous error", "error", err)
		}),
	)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Every service instance for this environment shares one queue group.
	requestPrefix := s.subject + "."
	sub, err := conn.QueueSubscribeSync(requestPrefix+"*", "confhub-client-config")
	if err != nil {
		return err
	}
	if err := sub.SetPendingLimits(128, 4<<20); err != nil {
		return err
	}
	startup, finish := context.WithTimeout(ctx, 2*time.Second)
	err = conn.FlushWithContext(startup)
	finish()
	if err != nil || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	if err := conn.LastError(); errors.Is(err, nats.ErrPermissionViolation) {
		return err
	}
	s.connection.Store(conn)
	defer s.connection.Store(nil)
	var jobs sync.WaitGroup
	defer func() { cancel(); jobs.Wait() }()
	slots := make(chan struct{}, parallelReads)
	// A digest subscription keeps polling cheap: clients ask for the revision of
	// their watched keys and only read the ones that moved. A broker ACL that
	// predates the subject must not take the read responder down with it.
	digestSub, err := conn.QueueSubscribeSync(s.subject+".digest.*", "confhub-client-config")
	if err != nil {
		slog.Warn("business NATS digest responder unavailable; clients fall back to per-key reads", "error", err)
		digestSub = nil
	} else if err := digestSub.SetPendingLimits(128, 4<<20); err != nil {
		return err
	}
	errs := make(chan error, 2)
	serve := func(sub *nats.Subscription, prefix string, handler func(context.Context, *nats.Msg, string, Resolve, int64, func(string, []byte) error)) {
		for {
			msg, err := sub.NextMsgWithContext(ctx)
			if err != nil {
				errs <- err
				return
			}
			app, ok := replyApp(msg.Subject, prefix, msg.Reply)
			if !ok {
				continue // Never reply outside the app authorized to publish this request.
			}
			userID := s.accounts[app]
			if userID == "" {
				publishStatus(conn.Publish, msg.Reply, "unauthorized")
				continue
			}
			// Wait for a worker slot instead of shedding the request. Bursts must
			// not fail while other instances still have capacity; the subscription
			// pending limits bound the queue.
			select {
			case slots <- struct{}{}:
				jobs.Go(func() {
					defer func() { <-slots }()
					request, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					handler(request, msg, userID, resolve, conn.MaxPayload(), conn.Publish)
				})
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			}
		}
	}
	jobs.Go(func() { serve(sub, requestPrefix, respond) })
	if digestSub != nil {
		jobs.Go(func() { serve(digestSub, s.subject+".digest.", respondDigest) })
	}
	err = <-errs
	cancel()
	return err
}

type response struct {
	Status   string            `json:"status"`
	Snapshot *config.Effective `json:"snapshot,omitempty"`
}

func publishStatus(publish func(string, []byte) error, reply, status string) {
	// All callers supply constant status strings with no user-controlled data.
	_ = publish(reply, []byte(`{"status":"`+status+`"}`))
}

func respond(ctx context.Context, msg *nats.Msg, userID string, resolve Resolve, brokerMax int64, publish func(string, []byte) error) {
	var request struct {
		Key  config.Key        `json:"key"`
		Tags map[string]string `json:"tags"`
	}
	fail := func(status string) { publishStatus(publish, msg.Reply, status) }
	if len(msg.Data) > maxRequest {
		fail("bad_request")
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(msg.Data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || request.Key.Validate() != nil {
		fail("bad_request")
		return
	}
	value, err := resolve(ctx, request.Key, request.Tags, userID)
	switch {
	case errors.Is(err, ErrUnauthorized):
		fail("unauthorized")
	case errors.Is(err, ErrForbidden):
		fail("forbidden")
	case errors.Is(err, config.ErrInvalid):
		fail("bad_request")
	case err != nil || ctx.Err() != nil:
		fail("unavailable")
	default:
		// This also avoids marshalling content that cannot fit in the broker's
		// negotiated max_payload, without allocating another large buffer for it.
		limit := brokerMax
		if int64(len(value.Content)) >= limit {
			fail("too_large")
			return
		}
		payload, err := json.Marshal(response{Status: "ok", Snapshot: &value})
		switch {
		case err != nil:
			fail("unavailable")
		case int64(len(payload)) > limit:
			fail("too_large")
		default:
			_ = publish(msg.Reply, payload)
		}
	}
}

// A digest request carries the keys one client watches plus the tags it reads
// with, so the revision it gets back is the revision its own Get would return.
type digestRequest struct {
	Keys []config.Key      `json:"keys"`
	Tags map[string]string `json:"tags,omitempty"`
}

type digestEntry struct {
	Sequence int64  `json:"sequence"`
	Revision int64  `json:"revision"`
	ID       string `json:"id,omitempty"`
	Deleted  bool   `json:"deleted"`
}

type digestResponse struct {
	Status  string        `json:"status"`
	Entries []digestEntry `json:"entries,omitempty"`
}

// respondDigest answers with metadata only: the content stays on the server
// until a revision actually moved. Authorization is the same as a full read,
// and one denial fails the whole request instead of hiding a partial answer.
func respondDigest(ctx context.Context, msg *nats.Msg, userID string, resolve Resolve, brokerMax int64, publish func(string, []byte) error) {
	fail := func(status string) { publishStatus(publish, msg.Reply, status) }
	if len(msg.Data) > maxRequest {
		fail("bad_request")
		return
	}
	var request digestRequest
	decoder := json.NewDecoder(bytes.NewReader(msg.Data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || len(request.Keys) == 0 || len(request.Keys) > maxDigestKeys {
		fail("bad_request")
		return
	}
	for _, key := range request.Keys {
		if key.Validate() != nil {
			fail("bad_request")
			return
		}
	}
	entries := make([]digestEntry, 0, len(request.Keys))
	for _, key := range request.Keys {
		value, err := resolve(ctx, key, request.Tags, userID)
		switch {
		case errors.Is(err, ErrUnauthorized):
			fail("unauthorized")
			return
		case errors.Is(err, ErrForbidden):
			fail("forbidden")
			return
		case errors.Is(err, config.ErrInvalid):
			fail("bad_request")
			return
		case err != nil || ctx.Err() != nil:
			fail("unavailable")
			return
		}
		entries = append(entries, digestEntry{Sequence: value.Sequence, Revision: value.Revision, ID: value.ID, Deleted: value.Deleted})
	}
	payload, err := json.Marshal(digestResponse{Status: "ok", Entries: entries})
	if err != nil || int64(len(payload)) > brokerMax {
		fail("unavailable")
		return
	}
	_ = publish(msg.Reply, payload)
}
