package confhub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

type clientCredentials struct {
	username string
	password string
}

type clientAuth struct {
	mu      sync.Mutex
	token   string
	expires time.Time
	wait    chan struct{}
}

// bearer returns an empty string when the client was created without
// credentials. A single login is shared by concurrent first reads.
func (c *Client) bearer(ctx context.Context) (string, error) {
	if c.credentials == nil {
		return "", nil
	}
	for {
		c.auth.mu.Lock()
		if c.auth.token != "" && time.Until(c.auth.expires) > 30*time.Second {
			token := c.auth.token
			c.auth.mu.Unlock()
			return token, nil
		}
		if c.auth.wait != nil {
			wait := c.auth.wait
			c.auth.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-wait:
			}
			continue
		}
		c.auth.wait = make(chan struct{})
		c.auth.mu.Unlock()
		token, expires, err := c.login(ctx)
		c.auth.mu.Lock()
		if err == nil {
			c.auth.token, c.auth.expires = token, expires
		}
		wait := c.auth.wait
		c.auth.wait = nil
		close(wait)
		c.auth.mu.Unlock()
		if err != nil {
			return "", err
		}
		return token, nil
	}
}

func (c *Client) invalidate(token string) {
	c.auth.mu.Lock()
	if c.auth.token == token {
		c.auth.token = ""
		c.auth.expires = time.Time{}
	}
	c.auth.mu.Unlock()
}

func (c *Client) login(ctx context.Context) (string, time.Time, error) {
	body, _ := json.Marshal(map[string]string{
		"account": c.credentials.username, "username": c.credentials.username, "password": c.credentials.password,
	})
	for _, address := range c.addresses {
		requestCtx, finish := context.WithTimeout(ctx, c.timeout)
		request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, address+"/api/client/login", bytes.NewReader(body))
		if err == nil {
			request.Header.Set("Content-Type", "application/json")
		}
		var response *http.Response
		if err == nil {
			response, err = c.http.Do(request)
		}
		if err != nil {
			finish()
			continue
		}
		var result struct {
			Token     string `json:"token"`
			ExpiresIn int    `json:"expires_in"`
		}
		if response.StatusCode == http.StatusOK {
			err = json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&result)
		} else if response.StatusCode == http.StatusUnauthorized {
			err = ErrUnauthorized
		} else if response.StatusCode == http.StatusForbidden {
			err = ErrForbidden
		}
		response.Body.Close()
		finish()
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return "", time.Time{}, err
		}
		if err != nil || result.Token == "" || result.ExpiresIn <= 0 {
			continue
		}
		return result.Token, time.Now().Add(time.Duration(result.ExpiresIn) * time.Second), nil
	}
	return "", time.Time{}, ErrUnavailable
}
