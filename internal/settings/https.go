package settings

import (
	"flag"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// HTTPSSettings configures TLS for the control console, independently of replication TLS.
type HTTPSSettings struct {
	Enabled           bool
	CertFile, KeyFile string
	Dir               string
	Hosts             []string

	enabledErr error
	hostList   string
}

func (h *HTTPSSettings) flags(f *flag.FlagSet, env func(string, string) string) {
	h.Enabled, h.enabledErr = strconv.ParseBool(env("HTTPS", "false"))
	f.BoolVar(&h.Enabled, "https", h.Enabled, "serve the control console over HTTPS")
	f.StringVar(&h.CertFile, "https-cert-file", env("HTTPS_CERT_FILE", ""), "control console certificate PEM")
	f.StringVar(&h.KeyFile, "https-key-file", env("HTTPS_KEY_FILE", ""), "control console private key PEM")
	f.StringVar(&h.Dir, "https-dir", env("HTTPS_DIR", "tls"), "directory for the persisted self-signed control console certificate and key")
	f.StringVar(&h.hostList, "https-hosts", env("HTTPS_HOSTS", "localhost,127.0.0.1,::1"), "comma-separated DNS names and IP addresses for a generated control console certificate")
}

func (h *HTTPSSettings) validate(f *flag.FlagSet) error {
	f.Visit(func(v *flag.Flag) {
		if v.Name == "https" {
			h.enabledErr = nil
		}
	})
	if h.enabledErr != nil {
		return fmt.Errorf("https must be boolean")
	}
	if !h.Enabled {
		return nil
	}
	if (h.CertFile == "") != (h.KeyFile == "") {
		return fmt.Errorf("https-cert-file and https-key-file must be specified together")
	}
	if h.CertFile != "" {
		return nil
	}
	if strings.TrimSpace(h.Dir) == "" {
		return fmt.Errorf("https-dir must not be empty")
	}
	for _, item := range strings.Split(h.hostList, ",") {
		host := strings.TrimSpace(item)
		if net.ParseIP(host) == nil && !validHTTPSDNSName(host) {
			return fmt.Errorf("invalid https-hosts entry %q: expected a DNS hostname or IP address", host)
		}
		h.Hosts = append(h.Hosts, host)
	}
	return nil
}

var httpsDNSLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func validHTTPSDNSName(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !httpsDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}
