// Package server exposes the management and client HTTP/WebSocket protocols.
package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/storage"
	"github.com/vincent-vinf/confhub/internal/syncer"
)

type Options struct {
	JWTSecret            string
	JWTExpiry            time.Duration
	CookieSecure         bool
	StaticDir            string
	Edge                 bool
	ReplicationToken     string
	ReplicationUsers     bool
	Context              context.Context
	ReplicationWorker    *replication.Worker
	ReplicationPublisher *replication.Publisher
	ReadOnly             bool
	DisableClientHTTP    bool
	ClientNATSReady      func() bool
	ClientAuth           string
	ClientTokenExpiry    time.Duration
	ClientUserCacheTTL   time.Duration
}
type Server struct {
	hub               *syncer.Hub
	store             *storage.Store
	options           Options
	router            *gin.Engine
	replicationSlots  chan struct{}
	clientUsers       *clientUserCache
	clientCredentials *clientCredentialCache
}

func New(store *storage.Store, hub *syncer.Hub, options Options) (*Server, error) {
	if options.ReadOnly && (options.Edge || options.ReplicationUsers || options.ReplicationToken != "" || options.ReplicationPublisher != nil || options.ReplicationWorker != nil) {
		return nil, errors.New("read-only mode cannot run cloud-edge replication")
	}
	if len(options.JWTSecret) < 32 || options.JWTExpiry <= 0 {
		return nil, errors.New("JWT secret must contain at least 32 bytes and expiry must be positive")
	}
	switch options.ClientAuth {
	case "":
		options.ClientAuth = ClientAuthOff
		if options.Edge && options.ReplicationUsers {
			options.ClientAuth = ClientAuthRequired
		}
	case ClientAuthOff, ClientAuthOptional, ClientAuthRequired:
	default:
		return nil, errors.New("client auth must be off, optional or required")
	}
	if options.Edge {
		store.DisableManagementWrites()
		if options.ReplicationUsers {
			// A token issued against a pre-existing local account must not
			// survive activation, even if its UUID and auth version match.
			mac := hmac.New(sha256.New, []byte(options.JWTSecret))
			mac.Write([]byte("confhub:edge-cloud-users:v1"))
			options.JWTSecret = string(mac.Sum(nil))
		}
	}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.SetTrustedProxies(nil)
	s := &Server{store: store, hub: hub, options: options, router: r, replicationSlots: make(chan struct{}, 128)}
	s.clientUsers = newClientUserCache(options.ClientUserCacheTTL)
	s.clientCredentials = newClientCredentialCache(options.JWTSecret, s.clientUsers)
	if options.ReadOnly {
		store.DisableWrites()
	}
	r.Use(s.readOnly, s.audit, gin.Recovery())
	if options.Edge {
		r.Use(func(c *gin.Context) {
			if !edgeReadRequest(c) {
				s.respond(c, nil, storage.ErrReadOnly)
				return
			}
			c.Next()
		})
	}
	r.Use(func(c *gin.Context) { c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<20); c.Next() })
	r.POST("/api/admin/login", s.sameOrigin, s.login)
	a := r.Group("/api/admin", s.authenticate, s.sameOrigin, s.authorize)
	a.POST("/logout", s.logout)
	a.GET("/me", s.me)
	a.GET("/clients", s.clients)
	a.GET("/client-tags", s.clientTags)
	a.GET("/configs/export", s.exportArchive)
	if options.Edge {
		s.edgeRoutes(a)
		r.GET("/api/edge/status", s.edgeStatus)
	} else {
		a.POST("/password", s.password)
		a.GET("/namespaces", s.namespaces)
		s.userRoutes(a)
		s.configRoutes(a)
		a.POST("/configs/import/preview", func(c *gin.Context) { s.importArchive(c, true) })
		a.POST("/configs/import", func(c *gin.Context) { s.importArchive(c, false) })
		a.GET("/audits", s.audits)
	}
	if !options.Edge && options.ReplicationToken != "" {
		if len(options.ReplicationToken) < 32 {
			return nil, errors.New("replication token must contain at least 32 bytes")
		}
		r.GET("/api/replication/watch", s.replicate)
	}
	r.POST("/api/client/login", s.clientLogin)
	if !options.DisableClientHTTP {
		r.GET("/api/client/config", s.clientAuthenticate, s.clientGet)
		r.GET("/api/client/watch", s.clientAuthenticate, s.watch)
	}
	r.GET("/health/live", func(c *gin.Context) { c.Status(200) })
	r.GET("/health/ready", func(c *gin.Context) {
		if s.hub == nil || !s.hub.Ready() || (options.DisableClientHTTP && options.ClientNATSReady != nil && !options.ClientNATSReady()) {
			c.Status(503)
			return
		}
		c.Status(200)
	})
	r.NoRoute(s.static)
	return s, nil
}
func (s *Server) Handler() http.Handler { return s.router }
func (s *Server) respond(c *gin.Context, value any, err error) {
	if err == nil {
		c.JSON(200, value)
		return
	}
	status := 500
	message := "internal server error"
	switch {
	case errors.Is(err, config.ErrNotFound):
		status = 404
		message = err.Error()
	case errors.Is(err, config.ErrConflict):
		status = 409
		message = err.Error()
	case errors.Is(err, config.ErrInvalid), errors.Is(err, config.ErrNotEmpty):
		status = 400
		message = err.Error()
	case errors.Is(err, syncer.ErrUnavailable), errors.Is(err, replication.ErrUninitialized):
		status = 503
		message = err.Error()
	case errors.Is(err, storage.ErrReadOnly):
		status = 403
		message = err.Error()
	case errors.Is(err, storage.ErrForbidden):
		status = 403
		message = "permission denied"
	case errors.Is(err, storage.ErrUnauthorized):
		status = 401
		message = "invalid credentials"
	}
	if status == 500 {
		slog.Error("request failed", "path", c.Request.URL.Path)
	}
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}
func bind(c *gin.Context, value any) bool {
	if err := c.ShouldBindJSON(value); err != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": "invalid request body"})
		return false
	}
	return true
}

// Strict management payloads reject retired fields instead of publishing to an
// unintended target. Keep decode errors specific rather than claiming beta edits.
func bindStrict(c *gin.Context, value any) bool {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": "invalid request body: " + err.Error()})
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		c.AbortWithStatusJSON(400, gin.H{"error": "invalid request body: expected one JSON object"})
		return false
	}
	return true
}
