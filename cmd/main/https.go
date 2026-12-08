package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/vincent-vinf/confhub/internal/settings"
)

const (
	consolePEM = "console.pem"
	consoleCRT = "console.crt"
)

func loadHTTPS(options settings.HTTPSSettings) (*tls.Config, error) {
	if !options.Enabled {
		return nil, nil
	}
	var pair tls.Certificate
	var err error
	if options.CertFile != "" || options.KeyFile != "" {
		pair, err = tls.LoadX509KeyPair(options.CertFile, options.KeyFile)
	} else {
		pair, err = loadSelfSignedHTTPS(options.Dir, options.Hosts)
	}
	if err != nil {
		return nil, fmt.Errorf("load control console HTTPS certificate: %w", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}

func loadSelfSignedHTTPS(dir string, hosts []string) (tls.Certificate, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return tls.Certificate{}, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return tls.Certificate{}, fmt.Errorf("HTTPS directory %q must be a real directory not writable by group or others", dir)
	}

	path := filepath.Join(dir, consolePEM)
	pair, err := readGeneratedHTTPS(path)
	if errors.Is(err, os.ErrNotExist) {
		bundle, err := generateHTTPS(hosts)
		if err != nil {
			return tls.Certificate{}, err
		}
		// Publish the private bundle without replacing a concurrent writer's pair.
		if err := publishHTTPS(path, bundle, 0600, false); err != nil {
			return tls.Certificate{}, err
		}
		pair, err = readGeneratedHTTPS(path)
		if err != nil {
			return tls.Certificate{}, err
		}
	} else if err != nil {
		return tls.Certificate{}, err
	}
	if err := exportHTTPSCertificate(filepath.Join(dir, consoleCRT), pair.Certificate[0]); err != nil {
		return tls.Certificate{}, fmt.Errorf("export public console certificate: %w", err)
	}
	return pair, nil
}

func exportHTTPSCertificate(path string, der []byte) error {
	contents := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() && info.Size() == int64(len(contents)) && info.Mode().Perm() == 0644 {
		existing, err := os.ReadFile(path)
		if err == nil && bytes.Equal(existing, contents) {
			return nil
		}
	}
	// This file is only a derived export. Replace stale contents atomically.
	return publishHTTPS(path, contents, 0644, true)
}

func readGeneratedHTTPS(path string) (tls.Certificate, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return tls.Certificate{}, fmt.Errorf("HTTPS bundle %q must be a regular file accessible only to its owner", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return tls.Certificate{}, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return tls.Certificate{}, err
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm()&0077 != 0 {
		return tls.Certificate{}, fmt.Errorf("HTTPS bundle %q changed while opening", path)
	}
	bundle, err := io.ReadAll(file)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(bundle, bundle)
}

func publishHTTPS(path string, contents []byte, mode os.FileMode, replace bool) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".console-*.pem")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(contents); err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if replace {
		if err := os.Rename(file.Name(), path); err != nil {
			return err
		}
	} else {
		if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := os.Remove(file.Name()); err != nil {
			return err
		}
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func generateHTTPS(hosts []string) ([]byte, error) {
	if len(hosts) == 0 {
		return nil, errors.New("no HTTPS hostnames configured")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cert := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "ConfHub Console"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			cert.IPAddresses = append(cert.IPAddresses, ip)
		} else {
			cert.DNSNames = append(cert.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})...), nil
}
