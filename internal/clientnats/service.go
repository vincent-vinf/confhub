// Package clientnats serves business configuration reads over NATS. It does
// not share a subject or a connection with cloud-edge replication.
//
// Requests carry the configuration group in the subject, so the broker ACL is
// the only authority for who may read which group:
//
//	confhub.client.v2.<site>.read.<namespace>.<group>
//	confhub.reply.v2.<site>.read.<namespace>.<group>.<request>
//
// The body names the configuration inside that group and cannot move the read
// to another one.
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

	"github.com/nats-io/nats.go"
	"github.com/vincent-vinf/confhub/internal/config"
)

const (
	// DefaultSubject is the request prefix; a deployment appends no site of its
	// own, so the configured value carries it: confhub.client.v2.<site>.
	DefaultSubject = "confhub.client.v2"
	requestToken   = "read"
	// Replies are bounded only by the broker's negotiated max_payload.
	maxRequest    = 256 << 10 // permits a full set of JSON-escaped tags
	parallelReads = 8
	// A digest request stays small enough for one datagram and one worker slot.
	maxDigestKeys = 64
)

var (
	requestSubject = regexp.MustCompile(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)
	// A namespace or group has to survive as exactly one subject token, so the
	// grammar is NATS' own and no escaping layer is needed.
	keyToken   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	replyToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}(\.[A-Za-z0-9_-]{1,64})?$`)
	// ErrUnauthorized and ErrForbidden distinguish an unavailable identity or
	// a denied grant from temporary storage/transport failures.
	ErrUnauthorized = errors.New("client authentication required")
	ErrForbidden    = errors.New("configuration access denied")
)

type Options struct {
	URL, Subject              string
	CAFile, CertFile, KeyFile string
}

// Resolve returns the effective snapshot for a key. The subject already fixed
// the namespace and group, so the caller cannot widen the read.
type Resolve func(context.Context, config.Key, map[string]string) (config.Effective, error)

type Service struct {
	servers, subject string
	// replyPrefix is the request prefix with its first two tokens swapped, so a
	// reply can never be routed to another site's inbox space.
	replyPrefix string
	tls         *tls.Config
	connection  atomic.Pointer[nats.Conn]
}

// replyPrefixFor derives confhub.reply.<rest> from confhub.client.<rest>.
func replyPrefixFor(subject string) (string, error) {
	rest, ok := strings.CutPrefix(subject, "confhub.client")
	if !ok {
		return "", errors.New(`business NATS request subject must start with "confhub.client."`)
	}
	return "confhub.reply" + rest, nil
}

func New(o Options) (*Service, error) {
	if !requestSubject.MatchString(o.Subject) || len(o.Subject) > 128 || strings.HasPrefix(o.Subject, "_INBOX.") {
		return nil, errors.New("invalid business NATS request subject")
	}
	replyPrefix, err := replyPrefixFor(o.Subject)
	if err != nil {
		return nil, err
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
	return &Service{servers: strings.Join(servers, ","), subject: o.Subject, replyPrefix: replyPrefix, tls: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{identity},
	}}, nil
}

func (s *Service) Ready() bool {
	conn := s.connection.Load()
	return conn != nil && conn.IsConnected()
}

// Subject reports the configured request prefix, which the installer and the
// acceptance probe both need to agree on.
func (s *Service) Subject() string { return s.subject }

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
	// Every service instance for this environment shares one queue group. The
	// subscription covers exactly <namespace>.<group> below the read token, so a
	// request can never name a second group in its body.
	requestPrefix := s.subject + "." + requestToken + "."
	sub, err := conn.QueueSubscribeSync(requestPrefix+"*.*", "confhub-client-config")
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
	serve := func() error {
		for {
			msg, err := sub.NextMsgWithContext(ctx)
			if err != nil {
				return err
			}
			namespace, group, ok := readSubject(msg.Subject, requestPrefix)
			if !ok {
				continue
			}
			if !s.replyAllowed(msg.Reply, namespace, group) {
				continue // Never reply outside the group that was asked for.
			}
			// Wait for a worker slot instead of shedding the request. Bursts must
			// not fail while other instances still have capacity; the subscription
			// pending limits bound the queue.
			select {
			case slots <- struct{}{}:
				jobs.Go(func() {
					defer func() { <-slots }()
					reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					respond(reqCtx, msg, namespace, group, resolve, conn.MaxPayload(), conn.Publish)
				})
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	err = serve()
	return err
}

// readSubject splits "<prefix><namespace>.<group>" and rejects anything that
// cannot be exactly those two tokens.
func readSubject(subject, prefix string) (string, string, bool) {
	rest, ok := strings.CutPrefix(subject, prefix)
	if !ok {
		return "", "", false
	}
	namespace, group, ok := strings.Cut(rest, ".")
	if !ok || !keyToken.MatchString(namespace) || !keyToken.MatchString(group) {
		return "", "", false
	}
	return namespace, group, true
}

// replyAllowed requires the reply to live in this site's reply prefix for the
// requested namespace and group, so a client cannot hand the responder a
// mailbox it is not entitled to read.
func (s *Service) replyAllowed(reply, namespace, group string) bool {
	if len(reply) > 192 {
		return false
	}
	prefix := s.replyPrefix + "." + requestToken + "." + namespace + "." + group + "."
	token, ok := strings.CutPrefix(reply, prefix)
	return ok && replyToken.MatchString(token)
}

type response struct {
	Status   string            `json:"status"`
	Snapshot *config.Effective `json:"snapshot,omitempty"`
}

func publishStatus(publish func(string, []byte) error, reply, status string) {
	// All callers supply constant status strings with no user-controlled data.
	_ = publish(reply, []byte(`{"status":"`+status+`"}`))
}

// request is the shared body for both operations. The namespace and group are
// absent on purpose: they come from the subject.
type request struct {
	Op      string            `json:"op"`
	DataID  string            `json:"data_id"`
	DataIDs []string          `json:"data_ids"`
	Tags    map[string]string `json:"tags"`
}

func decodeRequest(data []byte) (request, bool) {
	var body request
	if len(data) > maxRequest {
		return request{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF {
		return request{}, false
	}
	switch body.Op {
	case "get":
		if body.DataIDs != nil {
			return request{}, false
		}
	case "digest":
		if body.DataID != "" || len(body.DataIDs) == 0 || len(body.DataIDs) > maxDigestKeys {
			return request{}, false
		}
	default:
		return request{}, false
	}
	return body, true
}

// respond decodes one request and routes it by operation. The namespace and
// group always come from the subject.
func respond(ctx context.Context, msg *nats.Msg, namespace, group string, resolve Resolve, brokerMax int64, publish func(string, []byte) error) {
	body, ok := decodeRequest(msg.Data)
	if !ok {
		publishStatus(publish, msg.Reply, "bad_request")
		return
	}
	if body.Op == "digest" {
		respondDigest(ctx, msg, body, namespace, group, resolve, brokerMax, publish)
		return
	}
	fail := func(status string) { publishStatus(publish, msg.Reply, status) }
	key := config.Key{Namespace: namespace, Group: group, Name: body.DataID}
	if key.Validate() != nil {
		fail("bad_request")
		return
	}
	value, err := resolve(ctx, key, body.Tags)
	switch {
	case errors.Is(err, ErrUnauthorized):
		fail("unauthorized")
	case errors.Is(err, ErrForbidden):
		fail("forbidden")
	case errors.Is(err, config.ErrInvalid):
		fail("bad_request")
	case err != nil || ctx.Err() != nil:
		fail("unavailable")
	case int64(len(value.Content)) >= brokerMax && brokerMax > 0:
		fail("too_large")
	default:
		payload, err := json.Marshal(response{Status: "ok", Snapshot: &value})
		switch {
		case err != nil:
			fail("unavailable")
		case brokerMax > 0 && int64(len(payload)) > brokerMax:
			fail("too_large")
		default:
			_ = publish(msg.Reply, payload)
		}
	}
}

// A digest request names the configurations of one group and returns only their
// revisions, so a poll does not transfer content.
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
// because both operations travel on the group subject.
func respondDigest(ctx context.Context, msg *nats.Msg, body request, namespace, group string, resolve Resolve, brokerMax int64, publish func(string, []byte) error) {
	fail := func(status string) { publishStatus(publish, msg.Reply, status) }
	keys := make([]config.Key, 0, len(body.DataIDs))
	for _, name := range body.DataIDs {
		key := config.Key{Namespace: namespace, Group: group, Name: name}
		if key.Validate() != nil {
			fail("bad_request")
			return
		}
		keys = append(keys, key)
	}
	entries := make([]digestEntry, 0, len(keys))
	for _, key := range keys {
		value, err := resolve(ctx, key, body.Tags)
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
	if err != nil || (brokerMax > 0 && int64(len(payload)) > brokerMax) {
		fail("unavailable")
		return
	}
	_ = publish(msg.Reply, payload)
}
