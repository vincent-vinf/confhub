// Package clientnats serves business configuration reads over NATS. It does
// not share a subject or a connection with cloud-edge replication.
package clientnats

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
	DefaultSubject = "confhub.client.v1.get"
	maxPayload     = 8 << 20
	maxRequest     = 256 << 10 // permits a full set of JSON-escaped tags
	maxFrame       = 32 << 10
	frameHeader    = 1 + 4 // marker and big-endian byte offset
	parallelReads  = 8
)

var (
	requestSubject = regexp.MustCompile(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)
	replySubject   = regexp.MustCompile(`^_INBOX\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	// ErrUnauthorized and ErrForbidden let the responder distinguish missing or
	// rejected credentials from an unavailable service. HTTP uses its own
	// status codes; NATS encodes these as short reply markers.
	ErrUnauthorized = errors.New("client authentication required")
	ErrForbidden    = errors.New("configuration access denied")
)

type Options struct {
	URL, Subject              string
	CAFile, CertFile, KeyFile string
}

// Resolve receives the request credentials when client authentication is
// enabled. Empty credentials mean the request is anonymous; the resolver
// decides whether the configured authentication mode allows that.
type Resolve func(context.Context, config.Key, map[string]string, string, string) (config.Effective, error)

type Service struct {
	servers, subject string
	tls              *tls.Config
	connection       atomic.Pointer[nats.Conn]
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
	return &Service{servers: strings.Join(servers, ","), subject: o.Subject, tls: &tls.Config{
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
	for {
		msg, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			return err
		}
		app, ok := strings.CutPrefix(msg.Subject, requestPrefix)
		if !ok || app == "" || strings.Contains(app, ".") || len(msg.Reply) > 192 ||
			!replySubject.MatchString(msg.Reply) || !strings.HasPrefix(msg.Reply, "_INBOX."+app+".") {
			continue // Never reply outside the app authorized to publish this request.
		}
		select {
		case slots <- struct{}{}:
			jobs.Go(func() {
				defer func() { <-slots }()
				request, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				respond(request, msg, resolve, conn.MaxPayload(), conn.Publish)
			})
		default:
			_ = conn.Publish(msg.Reply, []byte{'E'})
		}
	}
}

func respond(ctx context.Context, msg *nats.Msg, resolve Resolve, brokerMax int64, publish func(string, []byte) error) {
	var request struct {
		Key      config.Key        `json:"key"`
		Tags     map[string]string `json:"tags"`
		Username string            `json:"username"`
		Password string            `json:"password"`
	}
	fail := func(marker byte) { _ = publish(msg.Reply, []byte{marker}) }
	if len(msg.Data) > maxRequest || json.Unmarshal(msg.Data, &request) != nil {
		fail('E')
		return
	}
	value, err := resolve(ctx, request.Key, request.Tags, request.Username, request.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrUnauthorized):
			fail('A')
		case errors.Is(err, ErrForbidden):
			fail('D')
		default:
			fail('E')
		}
		return
	}
	payload, err := json.Marshal(value)
	frameSize := int(min(brokerMax, maxFrame)) - frameHeader
	if err != nil || len(payload) > maxPayload || frameSize < 1 {
		fail('E')
		return
	}
	for offset := 0; offset < len(payload) && ctx.Err() == nil; {
		end := min(len(payload), offset+frameSize)
		frame := make([]byte, frameHeader+end-offset)
		frame[0] = 'C'
		if end == len(payload) {
			frame[0] = 'F'
		}
		binary.BigEndian.PutUint32(frame[1:frameHeader], uint32(offset))
		copy(frame[frameHeader:], payload[offset:end])
		if err := publish(msg.Reply, frame); err != nil {
			return
		}
		offset = end
	}
}
