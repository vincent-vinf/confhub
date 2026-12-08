package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"github.com/vincent-vinf/confhub/internal/clientnats"
	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/storage"
)

const (
	ClientAuthOff      = "off"
	ClientAuthOptional = "optional"
	ClientAuthRequired = "required"

	clientUserKey   = "confhub_client_user"
	clientExpiryKey = "confhub_client_expiry"
)

// Client reads reuse management users and grants. A short-lived token proves
// the password was checked once; each read still checks the current account
// snapshot so disabling a user or changing grants does not require re-login.
type clientUserCache struct {
	mu      sync.Mutex
	entries map[string]clientUserEntry
	group   singleflight.Group
	ttl     time.Duration
}

type clientUserEntry struct {
	user    storage.User
	expires time.Time
}

func newClientUserCache(ttl time.Duration) *clientUserCache {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	return &clientUserCache{entries: map[string]clientUserEntry{}, ttl: ttl}
}

func (c *clientUserCache) user(ctx context.Context, store *storage.Store, id string) (storage.User, error) {
	if store == nil {
		return storage.User{}, errors.New("client authentication requires a database")
	}
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.entries[id]
	c.mu.Unlock()
	if ok && now.Before(entry.expires) {
		return entry.user, nil
	}
	value, err, _ := c.group.Do(id, func() (any, error) {
		user, err := store.User(ctx, id)
		if err != nil {
			return storage.User{}, err
		}
		c.put(id, user, time.Now().Add(c.ttl))
		return user, nil
	})
	if err != nil {
		return storage.User{}, err
	}
	return value.(storage.User), nil
}

func (c *clientUserCache) put(id string, user storage.User, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 4096 {
		now := time.Now()
		for key, entry := range c.entries {
			if !now.Before(entry.expires) {
				delete(c.entries, key)
			}
		}
		for key := range c.entries {
			if len(c.entries) < 4096 {
				break
			}
			delete(c.entries, key)
		}
	}
	c.entries[id] = clientUserEntry{user: user, expires: expires}
}

func (c *clientUserCache) invalidate(id string) {
	c.mu.Lock()
	delete(c.entries, id)
	c.mu.Unlock()
}

type clientCredentialCache struct {
	mu         sync.Mutex
	entries    map[string]clientCredentialEntry
	group      singleflight.Group
	secret     string
	successTTL time.Duration
	failureTTL time.Duration
	users      *clientUserCache
	slots      chan struct{}
}

type clientCredentialEntry struct {
	userID      string
	authVersion int64
	expires     time.Time
	failed      bool
}

func newClientCredentialCache(secret string, users *clientUserCache) *clientCredentialCache {
	return &clientCredentialCache{entries: map[string]clientCredentialEntry{}, secret: secret, successTTL: time.Minute, failureTTL: 2 * time.Second, users: users, slots: make(chan struct{}, 4)}
}

func (c *clientCredentialCache) key(username, password string) string {
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *clientCredentialCache) entry(key string) (clientCredentialEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok && !time.Now().Before(entry.expires) {
		delete(c.entries, key)
		return clientCredentialEntry{}, false
	}
	return entry, ok
}

func (c *clientCredentialCache) put(key string, entry clientCredentialEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 4096 {
		now := time.Now()
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		for k := range c.entries {
			if len(c.entries) < 4096 {
				break
			}
			delete(c.entries, k)
		}
	}
	c.entries[key] = entry
}

func (c *clientCredentialCache) delete(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *clientCredentialCache) authenticate(ctx context.Context, store *storage.Store, username, password string) (storage.User, error) {
	if store == nil {
		return storage.User{}, errors.New("client authentication requires a database")
	}
	key := c.key(username, password)
	if entry, ok := c.entry(key); ok {
		if entry.failed {
			return storage.User{}, storage.ErrUnauthorized
		}
		user, err := c.users.user(ctx, store, entry.userID)
		if err == nil && user.Enabled && user.AuthVersion == entry.authVersion {
			return user, nil
		}
		c.delete(key)
		if err != nil && !errors.Is(err, config.ErrNotFound) {
			return storage.User{}, err
		}
	}
	value, err, _ := c.group.Do(key, func() (any, error) {
		select {
		case c.slots <- struct{}{}:
			defer func() { <-c.slots }()
		case <-ctx.Done():
			return storage.User{}, ctx.Err()
		}
		user, err := store.Authenticate(ctx, username, password)
		now := time.Now()
		if err != nil {
			if errors.Is(err, storage.ErrUnauthorized) {
				c.put(key, clientCredentialEntry{expires: now.Add(c.failureTTL), failed: true})
			}
			return storage.User{}, err
		}
		c.put(key, clientCredentialEntry{userID: user.ID, authVersion: user.AuthVersion, expires: now.Add(c.successTTL)})
		c.users.put(user.ID, user, now.Add(c.users.ttl))
		return user, nil
	})
	if err != nil {
		return storage.User{}, err
	}
	return value.(storage.User), nil
}

func clientTokenExpiry(base time.Duration) time.Duration {
	if base <= 0 {
		base = time.Hour
	}
	// Spread reconnects when many processes start together.
	return time.Duration(float64(base) * (0.9 + 0.2*rand.Float64()))
}

func (s *Server) clientLogin(c *gin.Context) {
	if s.options.ClientAuth == "" || s.options.ClientAuth == ClientAuthOff {
		c.AbortWithStatusJSON(403, gin.H{"error": "client authentication is disabled"})
		return
	}
	var body struct {
		Account  string `json:"account"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !bind(c, &body) {
		return
	}
	username := body.Username
	if username == "" {
		username = body.Account
	}
	if username == "" || body.Password == "" || body.Account != "" && body.Username != "" && body.Account != body.Username {
		c.Header("WWW-Authenticate", `Bearer realm="confhub"`)
		c.AbortWithStatusJSON(401, gin.H{"error": "invalid credentials"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	user, err := s.clientCredentials.authenticate(ctx, s.store, username, body.Password)
	if err != nil {
		if errors.Is(err, storage.ErrUnauthorized) {
			c.Header("WWW-Authenticate", `Bearer realm="confhub"`)
			c.AbortWithStatusJSON(401, gin.H{"error": "invalid credentials"})
			return
		}
		s.respond(c, nil, err)
		return
	}
	now := time.Now()
	claims := userClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: user.ID, Issuer: "confhub", Audience: jwt.ClaimStrings{"client"},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(clientTokenExpiry(s.options.ClientTokenExpiry))),
		},
		AuthVersion: user.AuthVersion,
		Kind:        "client",
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.options.JWTSecret))
	if err != nil {
		s.respond(c, nil, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.JSON(200, gin.H{"token": token, "expires_at": claims.ExpiresAt, "expires_in": int(time.Until(claims.ExpiresAt.Time).Seconds()), "username": user.Username})
}

func (s *Server) clientAuthenticate(c *gin.Context) {
	mode := s.options.ClientAuth
	if mode == "" || mode == ClientAuthOff {
		c.Next()
		return
	}
	raw := strings.TrimSpace(c.GetHeader("Authorization"))
	if raw == "" {
		if mode == ClientAuthRequired {
			s.clientUnauthorized(c)
			return
		}
		c.Next()
		return
	}
	parts := strings.Fields(raw)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		s.clientUnauthorized(c)
		return
	}
	claims := &userClaims{}
	token, err := jwt.ParseWithClaims(parts[1], claims, func(t *jwt.Token) (any, error) {
		return []byte(s.options.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired(), jwt.WithIssuer("confhub"), jwt.WithAudience("client"))
	if err != nil || !token.Valid || claims.Subject == "" || claims.Kind != "client" || claims.AuthVersion < 1 {
		s.clientUnauthorized(c)
		return
	}
	user, err := s.clientUsers.user(c.Request.Context(), s.store, claims.Subject)
	if errors.Is(err, config.ErrNotFound) || err == nil && (!user.Enabled || user.AuthVersion != claims.AuthVersion) {
		s.clientUnauthorized(c)
		return
	}
	if err != nil {
		s.respond(c, nil, err)
		return
	}
	c.Set(clientUserKey, user)
	if claims.ExpiresAt != nil {
		c.Set(clientExpiryKey, claims.ExpiresAt.Time)
	}
	c.Next()
}

func (s *Server) clientUnauthorized(c *gin.Context) {
	c.Header("WWW-Authenticate", `Bearer realm="confhub"`)
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
}

func clientIdentity(c *gin.Context) (storage.User, bool) {
	value, ok := c.Get(clientUserKey)
	if !ok {
		return storage.User{}, false
	}
	user, ok := value.(storage.User)
	return user, ok
}

func clientExpiry(c *gin.Context) time.Time {
	value, ok := c.Get(clientExpiryKey)
	if !ok {
		return time.Time{}
	}
	expiry, _ := value.(time.Time)
	return expiry
}

// An anonymous client in optional mode keeps the legacy unrestricted read
// path. Once a client presents credentials, its account grants always apply.
func (s *Server) clientAllowed(c *gin.Context, namespace, group string) bool {
	user, ok := clientIdentity(c)
	return !ok || user.Allows("config.read", namespace, group)
}

// clientRequestUser applies the configured authentication mode to one request
// that carries credentials directly (currently the NATS transport). HTTP
// requests authenticate through clientAuthenticate middleware instead.
func (s *Server) clientRequestUser(ctx context.Context, username, password string) (storage.User, bool, error) {
	if s.options.ClientAuth == "" || s.options.ClientAuth == ClientAuthOff {
		return storage.User{}, false, nil
	}
	if username == "" && password == "" && s.options.ClientAuth == ClientAuthOptional {
		return storage.User{}, false, nil
	}
	if username == "" || password == "" || len(username) > 64 || len(password) > 72 {
		return storage.User{}, false, clientnats.ErrUnauthorized
	}
	user, err := s.clientCredentials.authenticate(ctx, s.store, username, password)
	if err != nil {
		if errors.Is(err, storage.ErrUnauthorized) {
			return storage.User{}, false, clientnats.ErrUnauthorized
		}
		return storage.User{}, false, err
	}
	return user, true, nil
}

// ClientNATSConfig resolves a NATS request and enforces the same account grants
// as an HTTP read. Authentication is independent of the transport switch.
func (s *Server) ClientNATSConfig(ctx context.Context, key config.Key, tags map[string]string, username, password string) (config.Effective, error) {
	user, authenticated, err := s.clientRequestUser(ctx, username, password)
	if err != nil {
		return config.Effective{}, err
	}
	if authenticated && !user.Allows("config.read", key.Namespace, key.Group) {
		return config.Effective{}, clientnats.ErrForbidden
	}
	return s.ClientConfig(ctx, key, tags)
}
