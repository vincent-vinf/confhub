package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vincent-vinf/confhub/internal/settings"
)

func parseConsoleHTTPS(t *testing.T, env map[string]string, args ...string) (settings.HTTPSSettings, error) {
	t.Helper()
	args = append([]string{"--dsn=test", "--jwt-secret=" + strings.Repeat("a", 32)}, args...)
	s, err := settings.Parse(args, func(key string) string { return env[key] })
	return s.HTTPS, err
}

func TestConsoleHTTPSSettings(t *testing.T) {
	off, err := parseConsoleHTTPS(t, nil)
	if err != nil || off.Enabled {
		t.Fatalf("HTTPS must be opt-in: %+v, %v", off, err)
	}
	if config, err := loadHTTPS(off); config != nil || err != nil {
		t.Fatalf("disabled HTTPS: %v, %v", config, err)
	}
	configured, err := parseConsoleHTTPS(t, map[string]string{
		"CONFHUB_HTTPS": "true", "CONFHUB_HTTPS_DIR": "state/tls", "CONFHUB_HTTPS_HOSTS": "console.example, ::1",
	})
	if err != nil || !configured.Enabled || configured.Dir != "state/tls" || strings.Join(configured.Hosts, ",") != "console.example,::1" {
		t.Fatalf("HTTPS environment: %+v, %v", configured, err)
	}
	if _, err := parseConsoleHTTPS(t, map[string]string{"CONFHUB_HTTPS": "invalid"}, "--https=false"); err != nil {
		t.Fatalf("HTTPS flag did not override invalid environment: %v", err)
	}
	if _, err := parseConsoleHTTPS(t, map[string]string{"CONFHUB_HTTPS": "invalid"}); err == nil {
		t.Fatal("accepted invalid HTTPS boolean")
	}
	for _, arg := range []string{"--https-cert-file=cert.pem", "--https-hosts=", "--https-hosts=https://example.com", "--https-hosts=localhost:443", "--https-dir="} {
		if _, err := parseConsoleHTTPS(t, nil, "--https", arg); err == nil {
			t.Errorf("accepted invalid HTTPS setting %s", arg)
		}
	}
}

func TestConsoleHTTPSPersistsGeneratedPair(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	settings, err := parseConsoleHTTPS(t, nil, "--https", "--https-dir="+dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadHTTPS(settings)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion < tls.VersionTLS12 {
		t.Fatalf("TLS minimum = %x", cfg.MinVersion)
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Subject.CommonName == "" || leaf.Issuer.CommonName == "" {
		t.Fatalf("generated certificate must have nonempty subject and issuer: subject=%q issuer=%q", leaf.Subject, leaf.Issuer)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots}); err != nil {
			t.Errorf("verify generated certificate for %s: %v", host, err)
		}
	}

	path := filepath.Join(dir, consolePEM)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("bundle permissions = %o", info.Mode().Perm())
	}
	// Updating SAN settings must not silently rotate an existing identity.
	settings.Hosts = []string{"new.example"}
	reopened, err := loadHTTPS(settings)
	if err != nil || !bytes.Equal(leaf.Raw, reopened.Certificates[0].Certificate[0]) {
		t.Fatalf("generated identity changed on restart: %v", err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHTTPS(settings); err == nil {
		t.Fatal("loaded a generated private key readable by others")
	}
}

func TestConsoleHTTPSPublicExportTrustedByCurl(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is not installed")
	}
	dir := t.TempDir()
	cfg, err := loadHTTPS(settings.HTTPSSettings{Enabled: true, Dir: dir, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = cfg
	server.StartTLS()
	defer server.Close()
	cmd := exec.Command(curl, "--disable", "--noproxy", "*", "--fail", "--silent", "--show-error", "--max-time", "5", "--cacert", filepath.Join(dir, consoleCRT), server.URL)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("curl did not trust the generated certificate: %v: %s", err, output)
	}
}

func TestConsoleHTTPSRepairsPublicExport(t *testing.T) {
	dir := t.TempDir()
	options := settings.HTTPSSettings{Enabled: true, Dir: dir, Hosts: []string{"localhost"}}
	cfg, err := loadHTTPS(options)
	if err != nil {
		t.Fatal(err)
	}
	original := cfg.Certificates[0].Certificate[0]
	path := filepath.Join(dir, consoleCRT)
	assertPublicExport := func() {
		t.Helper()
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cert, rest := pem.Decode(contents)
		if cert == nil || cert.Type != "CERTIFICATE" || len(rest) != 0 || !bytes.Equal(cert.Bytes, original) {
			t.Fatal("expected only the persisted public certificate")
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0644 {
			t.Fatalf("expected a readable public export: %v, %v", info, err)
		}
	}
	assertPublicExport()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHTTPS(options); err != nil {
		t.Fatal(err)
	}
	assertPublicExport()
	if err := os.WriteFile(path, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHTTPS(options); err != nil {
		t.Fatal(err)
	}
	assertPublicExport()
}

func TestConsoleHTTPSCustomPair(t *testing.T) {
	dir := t.TempDir()
	bundle, err := generateHTTPS([]string{"console.example", "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	cert, key := pem.Decode(bundle)
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(cert), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, key, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadHTTPS(settings.HTTPSSettings{Enabled: true, CertFile: certPath, KeyFile: keyPath})
	if err != nil || !bytes.Equal(cert.Bytes, cfg.Certificates[0].Certificate[0]) {
		t.Fatalf("custom certificate not used: %v", err)
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"console.example", "192.0.2.1"} {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Errorf("custom certificate SAN %s: %v", host, err)
		}
	}
}

func TestConsoleHTTPSRejectsCorruptBundleWithoutReplacingIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, consolePEM)
	original := []byte("invalid PEM")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHTTPS(settings.HTTPSSettings{Enabled: true, Dir: dir, Hosts: []string{"localhost"}}); err == nil {
		t.Fatal("loaded a corrupt generated bundle")
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("overwrote a corrupt generated bundle: %v", err)
	}
}

func TestConsoleHTTPSConcurrentFirstStart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	type result struct {
		config *tls.Config
		err    error
	}
	const workers = 10
	results := make(chan result, workers)
	for range workers {
		go func() {
			config, err := loadHTTPS(settings.HTTPSSettings{Enabled: true, Dir: dir, Hosts: []string{"localhost"}})
			results <- result{config, err}
		}()
	}
	var first []byte
	for range workers {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
			continue
		}
		cert := r.config.Certificates[0].Certificate[0]
		if first == nil {
			first = cert
		} else if !bytes.Equal(first, cert) {
			t.Error("concurrent startups loaded different certificates")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 || entries[0].Name() != consoleCRT || entries[1].Name() != consolePEM {
		t.Fatalf("unexpected TLS directory contents: %v, %v", entries, err)
	}
}
