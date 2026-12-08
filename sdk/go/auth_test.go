package confhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestClientCredentialsLoginRefreshAndForbidden(t *testing.T) {
	var logins atomic.Int64
	var mu sync.Mutex
	tokens := map[string]bool{}
	expire := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/client/login":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				http.Error(w, "bad body", 400)
				return
			}
			if body["username"] != "reader" || body["password"] != "secret" || body["account"] != "reader" {
				http.Error(w, "invalid", 401)
				return
			}
			count := logins.Add(1)
			token := fmt.Sprintf("token-%d", count)
			mu.Lock()
			tokens[token] = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_in": 3600, "username": "reader"})
		case "/api/client/config":
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Lock()
			valid := tokens[token]
			if valid && expire {
				delete(tokens, token)
				expire = false
				valid = false
			}
			mu.Unlock()
			if !valid {
				http.Error(w, "unauthorized", 401)
				return
			}
			if r.URL.Query().Get("namespace") == "prod" {
				http.Error(w, "forbidden", 403)
				return
			}
			_ = json.NewEncoder(w).Encode(Snapshot{
				Key:      Key{Namespace: r.URL.Query().Get("namespace"), Group: r.URL.Query().Get("group"), Name: r.URL.Query().Get("name")},
				Sequence: 1, ID: "id", Revision: 1, Version: 1, Content: "value", Format: "text",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := New(Options{Addresses: []string{server.URL}, Username: "reader", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	key := Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "app"}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.Get(context.Background(), key); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := logins.Load(); got != 1 {
		t.Fatalf("concurrent reads logged in %d times", got)
	}
	if _, err := client.Get(context.Background(), Key{Namespace: "prod", Group: "DEFAULT_GROUP", Name: "app"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("forbidden read: %v", err)
	}
	mu.Lock()
	expire = true
	mu.Unlock()
	// The server rejects the cached token once; the SDK must log in again and retry.
	if _, err := client.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("token refresh did not log in again: %d", got)
	}
}

func TestClientCredentialValidationAndFailure(t *testing.T) {
	if _, err := New(Options{Addresses: []string{"http://127.0.0.1:1"}, Account: "a", Username: "b", Password: "c"}); err == nil {
		t.Fatal("mismatched account accepted")
	}
	if _, err := New(Options{Addresses: []string{"http://127.0.0.1:1"}, Username: "a"}); err == nil {
		t.Fatal("missing password accepted")
	}
	if _, err := New(Options{Addresses: []string{"http://127.0.0.1:1"}, Account: "reader", Password: "secret"}); err != nil {
		t.Fatalf("account alias rejected: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid", 401)
	}))
	defer server.Close()
	client, err := New(Options{Addresses: []string{server.URL}, Account: "reader", Password: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = client.Get(ctx, Key{Name: "app"})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong password: %v", err)
	}
}

func TestClientWebSocketUsesBearerToken(t *testing.T) {
	header := make(chan string, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/client/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "watch-token", "expires_in": 3600})
		case "/api/client/config":
			writeSnapshot(w, r)
		case "/api/client/watch":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			header <- r.Header.Get("Authorization")
			var message struct {
				Op  string `json:"op"`
				Key Key    `json:"key"`
			}
			if conn.ReadJSON(&message) != nil {
				return
			}
			_ = conn.WriteJSON(Snapshot{Key: message.Key, Sequence: 1, ID: "id", Revision: 1, Version: 1, Content: "value", Format: "text"})
			_, _, _ = conn.ReadMessage()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := New(Options{Addresses: []string{server.URL}, Username: "reader", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	received := make(chan Snapshot, 1)
	if err := client.Subscribe(ctx, Key{Name: "app"}, func(_ context.Context, value Snapshot) { received <- value }); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-header:
		if got != "Bearer watch-token" {
			t.Fatalf("websocket authorization: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("websocket was not connected")
	}
	select {
	case value := <-received:
		if value.Content != "value" {
			t.Fatalf("unexpected snapshot: %+v", value)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback timeout")
	}
}

func writeSnapshot(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode(Snapshot{
		Key:      Key{Namespace: r.URL.Query().Get("namespace"), Group: r.URL.Query().Get("group"), Name: r.URL.Query().Get("name")},
		Sequence: 1, ID: "id", Revision: 1, Version: 1, Content: "value", Format: "text",
	})
}
