// Package settings reads service settings exclusively from flags and environment.
package settings

import (
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/vincent-vinf/confhub/internal/clientnats"
	"github.com/vincent-vinf/confhub/internal/replication/transport"
)

type Settings struct {
	Listen, Database, DSN, AdminPassword, JWTSecret, StaticDir                       string
	PollInterval, SyncFailureTimeout, JWTExpiry, CleanupInterval, EventRetention     time.Duration
	CacheBytes                                                                       int64
	HistoryLimit                                                                     int
	CookieSecure                                                                     bool
	HTTPS                                                                            HTTPSSettings
	Migrate                                                                          bool
	Role, ReplicationTransport, ReplicationURL, ReplicationToken, ReplicationSubject string
	ReplicationLease, ReplicationStandbyInterval                                     time.Duration
	ReadOnly                                                                         bool
	ReplicationUsers                                                                 bool
	ReplicationNATSOptions                                                           []nats.Option
	ClientHTTP, ClientNATS                                                           bool
	ClientNATSOptions                                                                clientnats.Options
	ClientAuth                                                                       string
	ClientTokenExpiry                                                                time.Duration
}

func Parse(args []string, getenv func(string) string) (Settings, error) {
	s := Settings{}
	f := flag.NewFlagSet("confhub", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	env := func(name, fallback string) string {
		if v := getenv("CONFHUB_" + name); v != "" {
			return v
		}
		return fallback
	}
	f.StringVar(&s.Listen, "listen", env("LISTEN", ":8080"), "HTTP listen address")
	f.StringVar(&s.Database, "database", env("DATABASE", "postgres"), "postgres or mysql")
	f.StringVar(&s.DSN, "dsn", env("DSN", ""), "database DSN")
	f.StringVar(&s.AdminPassword, "admin-password", env("ADMIN_PASSWORD", ""), "initial admin password")
	f.StringVar(&s.JWTSecret, "jwt-secret", env("JWT_SECRET", ""), "shared JWT signing secret (at least 32 bytes)")
	f.StringVar(&s.StaticDir, "static-dir", env("STATIC_DIR", "/app/frontend"), "React build directory")
	s.HTTPS.flags(f, env)
	readOnly, readOnlyErr := strconv.ParseBool(env("READ_ONLY", "false"))
	f.BoolVar(&s.ReadOnly, "read-only", readOnly, "serve existing data without database writes")
	f.StringVar(&s.Role, "role", env("ROLE", "standalone"), "standalone, cloud or edge")
	f.StringVar(&s.ReplicationTransport, "replication-transport", env("REPLICATION_TRANSPORT", "websocket"), "websocket or nats")
	f.StringVar(&s.ReplicationURL, "replication-url", env("REPLICATION_URL", ""), "cloud WebSocket endpoint or NATS broker URL")
	f.StringVar(&s.ReplicationToken, "replication-token", env("REPLICATION_TOKEN", ""), "dedicated cloud-edge token (at least 32 bytes)")
	f.StringVar(&s.ReplicationSubject, "replication-subject", env("REPLICATION_SUBJECT", "confhub.replication"), "NATS replication subject prefix")
	replicationUsers, replicationUsersErr := strconv.ParseBool(env("REPLICATION_USERS", "false"))
	f.BoolVar(&s.ReplicationUsers, "replication-users", replicationUsers, "replicate cloud users to edge over verified TLS")
	var natsTLS transport.NATSClientTLS
	tlsRequired := f.String("replication-tls-required", env("REPLICATION_TLS_REQUIRED", "false"), "require verified TLS for NATS replication")
	f.StringVar(&natsTLS.CAFile, "replication-tls-ca-file", env("REPLICATION_TLS_CA_FILE", ""), "PEM CA bundle for NATS replication (default: system roots)")
	f.StringVar(&natsTLS.CertFile, "replication-tls-cert-file", env("REPLICATION_TLS_CERT_FILE", ""), "optional NATS replication client certificate PEM")
	f.StringVar(&natsTLS.KeyFile, "replication-tls-key-file", env("REPLICATION_TLS_KEY_FILE", ""), "optional NATS replication client private key PEM")
	f.StringVar(&s.ClientNATSOptions.URL, "client-nats-url", env("CLIENT_NATS_URL", ""), "business NATS broker tls:// URLs")
	f.StringVar(&s.ClientNATSOptions.Subject, "client-nats-subject", env("CLIENT_NATS_SUBJECT", clientnats.DefaultSubject), "business NATS request subject prefix")
	f.StringVar(&s.ClientNATSOptions.CAFile, "client-nats-ca-file", env("CLIENT_NATS_CA_FILE", ""), "PEM CA for business NATS broker verification")
	f.StringVar(&s.ClientNATSOptions.CertFile, "client-nats-cert-file", env("CLIENT_NATS_CERT_FILE", ""), "business NATS mTLS client certificate")
	f.StringVar(&s.ClientNATSOptions.KeyFile, "client-nats-key-file", env("CLIENT_NATS_KEY_FILE", ""), "business NATS mTLS client key")
	f.StringVar(&s.ClientNATSOptions.Accounts, "client-nats-accounts", env("CLIENT_NATS_ACCOUNTS", ""), "business NATS app:user UUID bindings (comma-separated)")
	f.StringVar(&s.ClientAuth, "client-auth", env("CLIENT_AUTH", "required"), "client authentication for HTTP/WS: off, optional or required")
	// Register string defaults so invalid environment values are rejected rather
	// than silently replaced by defaults.
	values := map[string]*string{}
	for _, v := range []struct{ name, key, def string }{
		{"poll-interval", "POLL_INTERVAL", "1s"}, {"sync-failure-timeout", "SYNC_FAILURE_TIMEOUT", "10s"},
		{"jwt-expiry", "JWT_EXPIRY", "2h"}, {"cleanup-interval", "CLEANUP_INTERVAL", "1m"}, {"event-retention", "EVENT_RETENTION", "24h"},
		{"cache-bytes", "CACHE_BYTES", "67108864"}, {"history-limit", "HISTORY_LIMIT", "100"}, {"cookie-secure", "COOKIE_SECURE", "false"},
		{"replication-lease", "REPLICATION_LEASE", "30s"},
		{"replication-standby-interval", "REPLICATION_STANDBY_INTERVAL", "5s"},
		{"client-http", "CLIENT_HTTP", "true"}, {"client-nats", "CLIENT_NATS", "false"},
		{"client-token-expiry", "CLIENT_TOKEN_EXPIRY", "1h"},
	} {
		p := new(string)
		f.StringVar(p, v.name, env(v.key, v.def), v.key)
		values[v.name] = p
	}
	if len(args) > 0 && args[0] == "migrate" {
		s.Migrate = true
		args = args[1:]
	}
	if err := f.Parse(args); err != nil {
		return s, err
	}
	if err := s.HTTPS.validate(f); err != nil {
		return s, err
	}
	// An explicit flag overrides the environment, including an invalid value.
	clientAuthConfigured := env("CLIENT_AUTH", "") != ""
	f.Visit(func(v *flag.Flag) {
		if v.Name == "read-only" {
			readOnlyErr = nil
		}
		if v.Name == "replication-users" {
			replicationUsersErr = nil
		}
		if v.Name == "client-auth" {
			clientAuthConfigured = true
		}
	})
	if replicationUsersErr != nil {
		return s, fmt.Errorf("replication-users must be boolean")
	}
	// Preserve legacy edge client access unless replicated users are enabled.
	if s.Role == "edge" && !s.ReplicationUsers && !clientAuthConfigured {
		s.ClientAuth = "optional"
	}
	if readOnlyErr != nil {
		return s, fmt.Errorf("read-only must be boolean")
	}
	if s.ReadOnly && s.Migrate {
		return s, fmt.Errorf("migrate is unavailable in read-only mode; migrate the writable database")
	}
	if f.NArg() != 0 {
		return s, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	for name, p := range map[string]*time.Duration{"poll-interval": &s.PollInterval, "sync-failure-timeout": &s.SyncFailureTimeout, "jwt-expiry": &s.JWTExpiry, "cleanup-interval": &s.CleanupInterval, "event-retention": &s.EventRetention, "replication-lease": &s.ReplicationLease, "replication-standby-interval": &s.ReplicationStandbyInterval, "client-token-expiry": &s.ClientTokenExpiry} {
		v, err := time.ParseDuration(*values[name])
		if err != nil || v <= 0 {
			return s, fmt.Errorf("%s must be a positive duration", name)
		}
		*p = v
	}
	if s.PollInterval < time.Millisecond || s.SyncFailureTimeout < 2*time.Millisecond {
		return s, fmt.Errorf("poll-interval must be at least 1ms and sync-failure-timeout at least 2ms")
	}
	if s.PollInterval > s.SyncFailureTimeout/2 {
		return s, fmt.Errorf("poll-interval must not exceed half of sync-failure-timeout")
	}
	var err error
	s.CacheBytes, err = strconv.ParseInt(*values["cache-bytes"], 10, 64)
	if err != nil || s.CacheBytes < 0 {
		return s, fmt.Errorf("cache-bytes must be nonnegative")
	}
	s.HistoryLimit, err = strconv.Atoi(*values["history-limit"])
	if err != nil || s.HistoryLimit < 1 {
		return s, fmt.Errorf("history-limit must be positive")
	}
	for name, p := range map[string]*bool{"cookie-secure": &s.CookieSecure, "client-http": &s.ClientHTTP, "client-nats": &s.ClientNATS} {
		*p, err = strconv.ParseBool(*values[name])
		if err != nil {
			return s, fmt.Errorf("%s must be boolean", name)
		}
	}
	if s.Database != "postgres" && s.Database != "mysql" {
		return s, fmt.Errorf("database must be postgres or mysql")
	}
	switch s.ClientAuth {
	case "off", "optional", "required":
	default:
		return s, fmt.Errorf("client-auth must be off, optional or required")
	}
	if s.DSN == "" {
		return s, fmt.Errorf("dsn is required")
	}
	if !s.Migrate && len(s.JWTSecret) < 32 {
		return s, fmt.Errorf("jwt-secret must contain at least 32 bytes")
	}
	if s.Role != "standalone" && s.Role != "cloud" && s.Role != "edge" {
		return s, fmt.Errorf("role must be standalone, cloud or edge")
	}
	if s.ReplicationUsers && s.Role == "standalone" {
		return s, fmt.Errorf("replication-users requires cloud or edge role")
	}
	if s.ReadOnly && s.Role != "standalone" {
		return s, fmt.Errorf("read-only requires standalone role; edge already rejects management writes and must persist replication data")
	}
	if s.ReplicationTransport != "websocket" && s.ReplicationTransport != "nats" {
		return s, fmt.Errorf("replication-transport must be websocket or nats")
	}
	if s.ReplicationLease < 3*time.Second {
		return s, fmt.Errorf("replication-lease must be at least 3s")
	}
	if !s.Migrate && s.ClientNATS && s.Role != "standalone" && s.ReplicationTransport == "nats" &&
		(s.ClientNATSOptions.Subject == s.ReplicationSubject || strings.HasPrefix(s.ClientNATSOptions.Subject, s.ReplicationSubject+".")) {
		return s, fmt.Errorf("business NATS subject must not use the replication subject namespace")
	}
	if !s.Migrate && s.Role != "standalone" {
		if len(s.ReplicationToken) < 32 {
			return s, fmt.Errorf("replication-token must contain at least 32 bytes")
		}
		if s.ReplicationTransport == "nats" {
			if !transport.ValidSubject(s.ReplicationSubject) {
				return s, fmt.Errorf("invalid NATS replication subject")
			}
			natsTLS.Required, err = strconv.ParseBool(*tlsRequired)
			if err != nil {
				return s, fmt.Errorf("replication-tls-required must be boolean")
			}
			for _, seed := range strings.Split(s.ReplicationURL, ",") {
				u, err := url.Parse(strings.TrimSpace(seed))
				if err != nil || u.Hostname() == "" || (u.Scheme != "nats" && u.Scheme != "tls") || strings.Contains(seed, "#") || u.RawQuery != "" || u.ForceQuery || (u.Path != "" && u.Path != "/") {
					return s, fmt.Errorf("invalid NATS replication URL")
				}
				if port := u.Port(); port != "" {
					number, err := strconv.ParseUint(port, 10, 16)
					if err != nil || number == 0 {
						return s, fmt.Errorf("invalid NATS replication URL port")
					}
				} else if u.Path != "" {
					// nats.go appends its default port to the seed string, not to the URL host.
					return s, fmt.Errorf("invalid NATS replication URL: a trailing slash requires an explicit port")
				}
				natsTLS.Required = natsTLS.Required || u.Scheme == "tls"
			}
			if s.ReplicationUsers && !natsTLS.Required {
				return s, fmt.Errorf("replication-users requires verified NATS TLS (replication-tls-required or tls://)")
			}
			s.ReplicationNATSOptions, err = natsTLS.Options()
			if err != nil {
				return s, err
			}
		} else if s.Role == "cloud" && s.ReplicationUsers && !s.HTTPS.Enabled {
			return s, fmt.Errorf("replication-users over WebSocket requires HTTPS on the cloud listener")
		} else if s.Role == "edge" {
			u, err := url.Parse(s.ReplicationURL)
			if err != nil || u.Host == "" || u.Fragment != "" || u.RawQuery != "" {
				return s, fmt.Errorf("invalid replication-url")
			}
			if (u.Scheme != "ws" && u.Scheme != "wss") || u.User != nil {
				return s, fmt.Errorf("websocket replication-url must use ws or wss without user info")
			}
			if s.ReplicationUsers && u.Scheme != "wss" {
				return s, fmt.Errorf("replication-users requires a wss:// replication-url")
			}
		}
	}
	return s, nil
}
func FromEnvironment(args []string) (Settings, error) { return Parse(args, os.Getenv) }
