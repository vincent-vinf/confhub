package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
)

// clientLogin creates a reader for this run's namespace and, when the target
// server enables client authentication, obtains a bearer token. Older or
// explicitly anonymous deployments keep using the legacy unauthenticated path.
func (r *runner) clientLogin() {
	r.clientPassword = testPassword()
	// The permissions scenario owns a separate reader whose grants it changes.
	r.clientUser = r.createUser("sdk-reader", r.clientPassword, []grant{{Namespace: r.namespace, Access: "read"}})
	raw, err := json.Marshal(object{"username": r.clientUser.Username, "password": r.clientPassword})
	must(err)
	response, err := r.httpClient().Post(r.addresses[0]+"/api/client/login", "application/json", bytes.NewReader(raw))
	must(err)
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	switch response.StatusCode {
	case http.StatusOK:
		var login struct {
			Token string `json:"token"`
		}
		decode(body, &login)
		require(login.Token != "", "client login returned no token")
		r.clientToken = login.Token
	case http.StatusForbidden, http.StatusNotFound:
		// Authentication disabled, or a server predating the endpoint.
	default:
		require(false, "client login returned %d: %s", response.StatusCode, body)
	}
	// optional mode serves anonymous reads even when login is available.
	r.clientAnonymous = r.clientStatus("/api/client/config?namespace="+url.QueryEscape(r.namespace)+"&group=cases&name=missing") != http.StatusUnauthorized
}

func (r *runner) httpClient() *http.Client {
	return &http.Client{Timeout: r.timeout}
}

func (r *runner) clientHeaders() http.Header {
	headers := http.Header{}
	if r.clientToken != "" {
		headers.Set("Authorization", "Bearer "+r.clientToken)
	}
	return headers
}

func (r *runner) clientStatus(path string) int {
	request, err := http.NewRequest(http.MethodGet, r.addresses[0]+path, nil)
	must(err)
	response, err := r.httpClient().Do(request)
	must(err)
	response.Body.Close()
	return response.StatusCode
}

func (r *runner) clientGet(path string) (int, []byte, error) {
	response, body, err := r.clientResponse(0, path)
	if response == nil {
		return 0, body, err
	}
	return response.StatusCode, body, err
}

func (r *runner) clientResponse(index int, path string) (*http.Response, []byte, error) {
	request, err := http.NewRequest(http.MethodGet, r.addresses[index]+path, nil)
	if err != nil {
		return nil, nil, err
	}
	for key, values := range r.clientHeaders() {
		request.Header[key] = values
	}
	response, err := r.httpClient().Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return response, body, err
}
