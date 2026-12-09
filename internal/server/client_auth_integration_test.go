package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"

	"github.com/vincent-vinf/confhub/internal/clientnats"
	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/server"
	"github.com/vincent-vinf/confhub/internal/storage"
	"github.com/vincent-vinf/confhub/internal/syncer"
	"github.com/vincent-vinf/confhub/internal/testutil"
)

const clientAuthSecret = "0123456789abcdef0123456789abcdef"

func clientAuthRequest(t *testing.T, base, method, path, token string, want int) []byte {
	t.Helper()
	request, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != want {
		t.Fatalf("%s %s: want %d got %d: %s", method, path, want, response.StatusCode, body)
	}
	return body
}

func clientLogin(t *testing.T, base, account, username, password string, want int) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"account": account, "username": username, "password": password})
	response, err := http.Post(base+"/api/client/login", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != want {
		t.Fatalf("client login: want %d got %d: %s", want, response.StatusCode, body)
	}
	if want != 200 {
		return ""
	}
	var result struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
		Username  string `json:"username"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Token == "" || result.ExpiresIn <= 0 || result.Username != "reader" {
		t.Fatalf("invalid login response: %s (%v)", body, err)
	}
	return result.Token
}

func TestEdgeClientLoginUsesCloudUserAndInvalidatesLegacyTokens(t *testing.T) {
	cloud, edge := testutil.Store(t), testutil.Store(t)
	ctx := t.Context()
	if _, err := cloud.CreateUser(ctx, "reader", "reader-password", storage.UserInput{Enabled: true, Grants: []storage.Grant{{Access: "read"}}}); err != nil {
		t.Fatal(err)
	}
	opts := server.Options{JWTSecret: clientAuthSecret, JWTExpiry: time.Hour, ClientAuth: server.ClientAuthRequired}
	cloudApp, err := server.New(cloud, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	cloudHTTP := httptest.NewServer(cloudApp.Handler())
	defer cloudHTTP.Close()
	// A pre-activation token using the same configured signing key, user ID and
	// auth version must still be rejected after the authority has changed.
	oldToken := clientLogin(t, cloudHTTP.URL, "", "reader", "reader-password", 200)
	cloud.EnableUserReplication()
	edge.EnableUserReplication()
	opts.Edge, opts.ReplicationUsers = true, true
	edgeApp, err := server.New(edge, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	edgeHTTP := httptest.NewServer(edgeApp.Handler())
	defer edgeHTTP.Close()
	clientLogin(t, edgeHTTP.URL, "", "reader", "not-yet-replicated", 401)
	lease, ok, err := edge.AcquireMirrorLease(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire mirror lease: %v, %v", ok, err)
	}
	var buffer bytes.Buffer
	batch, err := cloud.Export(ctx, replication.Cursor{}, &buffer)
	if err != nil {
		t.Fatal(err)
	}
	if err := edge.ApplyMirror(ctx, lease, batch, &buffer); err != nil {
		t.Fatal(err)
	}
	const missing = "/api/client/config?name=missing"
	clientAuthRequest(t, edgeHTTP.URL, "GET", missing, oldToken, 401)
	newToken := clientLogin(t, edgeHTTP.URL, "", "reader", "reader-password", 200)
	clientAuthRequest(t, edgeHTTP.URL, "GET", missing, newToken, 404)
}

func TestClientCredentialsShareConsoleGrants(t *testing.T) {
	store := testutil.Store(t)
	ctx := context.Background()
	for _, namespace := range []string{"dev", "prod"} {
		if err := store.CreateNamespace(ctx, namespace); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateGroup(ctx, namespace, "apps"); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []config.Key{
		{Namespace: "dev", Group: "apps", Name: "app"},
		{Namespace: "prod", Group: "apps", Name: "app"},
	} {
		if _, err := store.Save(ctx, key, config.Edit{Content: key.Namespace, Format: "text"}); err != nil {
			t.Fatal(err)
		}
	}
	user, err := store.CreateUser(ctx, "reader", "reader-password", storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "dev", Group: "apps", Access: "read"}}})
	if err != nil {
		t.Fatal(err)
	}
	app, err := server.New(store, nil, server.Options{
		JWTSecret: clientAuthSecret, JWTExpiry: time.Hour,
		ClientAuth: server.ClientAuthRequired, ClientUserCacheTTL: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", "", 401)
	if got := clientLogin(t, ts.URL, "", "reader", "wrong-password", 401); got != "" {
		t.Fatal("wrong password accepted")
	}
	if got := clientLogin(t, ts.URL, "other", "reader", "reader-password", 401); got != "" {
		t.Fatal("mismatched account accepted")
	}
	token := clientLogin(t, ts.URL, "reader", "reader", "reader-password", 200)
	if alias := clientLogin(t, ts.URL, "reader", "", "reader-password", 200); alias == "" {
		t.Fatal("account-only login failed")
	}
	if body := clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", token, 200); !strings.Contains(string(body), `"content":"dev"`) {
		t.Fatalf("allowed read: %s", body)
	}
	clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=prod&group=apps&name=app", token, 403)
	// A client token cannot become a management session.
	clientAuthRequest(t, ts.URL, "GET", "/api/admin/me", token, 401)

	// Permissions changes apply to an existing token without re-login.
	if _, err := store.UpdateUser(ctx, user.ID, user.Revision, storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "prod", Group: "apps", Access: "read"}}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", token, 403)
	clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=prod&group=apps&name=app", token, 200)

	// Disabling the account revokes tokens on the next account snapshot read.
	updated, err := store.User(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateUser(ctx, user.ID, updated.Revision, storage.UserInput{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	clientAuthRequest(t, ts.URL, "GET", "/api/client/config?namespace=prod&group=apps&name=app", token, 401)
}

func TestClientAuthenticationModesAndTokenExpiry(t *testing.T) {
	store := testutil.Store(t)
	ctx := context.Background()
	if err := store.CreateNamespace(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateGroup(ctx, "dev", "apps"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(ctx, config.Key{Namespace: "dev", Group: "apps", Name: "app"}, config.Edit{Content: "one", Format: "text"}); err != nil {
		t.Fatal(err)
	}
	reader, err := store.CreateUser(ctx, "reader", "reader-password", storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "dev", Group: "apps", Access: "read"}}})
	if err != nil {
		t.Fatal(err)
	}
	optional, err := server.New(store, nil, server.Options{JWTSecret: clientAuthSecret, JWTExpiry: time.Hour, ClientAuth: server.ClientAuthOptional, ClientUserCacheTTL: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	optionalServer := httptest.NewServer(optional.Handler())
	defer optionalServer.Close()
	clientAuthRequest(t, optionalServer.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", "", 200)
	token := clientLogin(t, optionalServer.URL, "", "reader", "reader-password", 200)
	clientAuthRequest(t, optionalServer.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", token, 200)
	clientAuthRequest(t, optionalServer.URL, "GET", "/api/client/config?namespace=public&group=app&name=app", token, 403)
	clientAuthRequest(t, optionalServer.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", "invalid", 401)

	off, err := server.New(store, nil, server.Options{JWTSecret: clientAuthSecret, JWTExpiry: time.Hour, ClientAuth: server.ClientAuthOff})
	if err != nil {
		t.Fatal(err)
	}
	offServer := httptest.NewServer(off.Handler())
	defer offServer.Close()
	clientAuthRequest(t, offServer.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", "", 200)
	clientLogin(t, offServer.URL, "", "reader", "reader-password", 403)

	expired := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": reader.ID, "iss": "confhub", "aud": "client", "kind": "client", "auth_version": reader.AuthVersion,
		"exp": time.Now().Add(-time.Minute).Unix(),
	})
	expiredToken, err := expired.SignedString([]byte(clientAuthSecret))
	if err != nil {
		t.Fatal(err)
	}
	clientAuthRequest(t, optionalServer.URL, "GET", "/api/client/config?namespace=dev&group=apps&name=app", expiredToken, 401)
}

func TestClientPermissionsApplyToWebSocketSubscriptions(t *testing.T) {
	store := testutil.Store(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := syncer.New(store, syncer.Options{PollInterval: 10 * time.Millisecond, FailureTimeout: time.Second, CacheBytes: 1024})
	go hub.Run(ctx)
	for deadline := time.Now().Add(time.Second); !hub.Ready(); {
		if time.Now().After(deadline) {
			t.Fatal("hub not ready")
		}
		time.Sleep(time.Millisecond)
	}
	for _, namespace := range []string{"dev", "prod"} {
		if err := store.CreateNamespace(ctx, namespace); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateGroup(ctx, namespace, "apps"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Save(ctx, config.Key{Namespace: namespace, Group: "apps", Name: "app"}, config.Edit{Content: namespace, Format: "text"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateUser(ctx, "reader", "reader-password", storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "dev", Group: "apps", Access: "read"}}}); err != nil {
		t.Fatal(err)
	}
	app, err := server.New(store, hub, server.Options{JWTSecret: clientAuthSecret, JWTExpiry: time.Hour, ClientAuth: server.ClientAuthRequired, ClientUserCacheTTL: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	base, _ := url.Parse(ts.URL)
	base.Scheme = "ws"
	base.Path = "/api/client/watch"
	if _, response, err := websocket.DefaultDialer.Dial(base.String(), nil); err == nil || response == nil || response.StatusCode != 401 {
		t.Fatalf("anonymous websocket: %v %+v", err, response)
	}
	token := clientLogin(t, ts.URL, "", "reader", "reader-password", 200)
	headers := http.Header{"Authorization": {"Bearer " + token}}
	conn, _, err := websocket.DefaultDialer.Dial(base.String(), headers)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	allowed := config.Key{Namespace: "dev", Group: "apps", Name: "app"}
	if err := conn.WriteJSON(map[string]any{"op": "subscribe", "key": allowed}); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	var value config.Effective
	if err := conn.ReadJSON(&value); err != nil || value.Content != "dev" {
		t.Fatalf("allowed subscription: %+v %v", value, err)
	}
	if err := conn.WriteJSON(map[string]any{"op": "subscribe", "key": config.Key{Namespace: "prod", Group: "apps", Name: "app"}}); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if err := conn.ReadJSON(&value); err == nil {
		t.Fatal("denied subscription remained open")
	} else if closeError, ok := err.(*websocket.CloseError); !ok || closeError.Code != websocket.ClosePolicyViolation {
		t.Fatalf("unexpected close: %v", err)
	}
}

func TestClientNATSUsesMappedAccountAndGrants(t *testing.T) {
	store := testutil.Store(t)
	ctx := context.Background()
	for _, namespace := range []string{"dev", "prod"} {
		if err := store.CreateNamespace(ctx, namespace); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateGroup(ctx, namespace, "apps"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Save(ctx, config.Key{Namespace: namespace, Group: "apps", Name: "app"}, config.Edit{Content: namespace, Format: "text"}); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := store.CreateUser(ctx, "reader", "reader-password", storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "dev", Group: "apps", Access: "read"}}})
	if err != nil {
		t.Fatal(err)
	}
	app, err := server.New(store, nil, server.Options{JWTSecret: clientAuthSecret, JWTExpiry: time.Hour, ClientAuth: server.ClientAuthOff, ClientUserCacheTTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	dev := config.Key{Namespace: "dev", Group: "apps", Name: "app"}
	prod := config.Key{Namespace: "prod", Group: "apps", Name: "app"}
	check := func(key config.Key, userID, content string, wantErr error) {
		t.Helper()
		value, err := app.ClientNATSConfig(ctx, key, nil, userID)
		if !errors.Is(err, wantErr) || value.Content != content {
			t.Fatalf("value=%q error=%v, want content=%q error=%v", value.Content, err, content, wantErr)
		}
	}
	// Switching HTTP auth off must not allow anonymous or unrestricted NATS.
	check(dev, "", "", clientnats.ErrUnauthorized)
	check(dev, "12345678-1234-1234-1234-123456789abc", "", clientnats.ErrUnauthorized)
	check(dev, reader.ID, "dev", nil)
	check(prod, reader.ID, "", clientnats.ErrForbidden)

	reader, err = store.UpdateUser(ctx, reader.ID, reader.Revision, storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "prod", Group: "apps", Access: "read"}}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond) // expire the deliberately short account snapshot cache
	check(dev, reader.ID, "", clientnats.ErrForbidden)
	check(prod, reader.ID, "prod", nil)
	if _, err := store.UpdateUser(ctx, reader.ID, reader.Revision, storage.UserInput{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	check(prod, reader.ID, "", clientnats.ErrUnauthorized)
}
