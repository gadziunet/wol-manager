package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	unifiTimeout    = 8 * time.Second
	unifiMaxBody    = 64 << 10
	unifiMinVersion = "11.1.58" // first UniFi Network version with Wake-on-LAN
)

var (
	unifiSiteRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	unifiKeyRe  = regexp.MustCompile(`^[\x21-\x7e]{8,256}$`)
	unifiPinRe  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// UniFiConfig is the optional connection to a UniFi console. The key cannot be
// hashed, because it is sent with every request. It never leaves the server
// through the API of this application.
type UniFiConfig struct {
	URL    string `json:"url"`
	Site   string `json:"site"`
	APIKey string `json:"apiKey"`
	// CertSHA256 is the fingerprint of a certificate the administrator chose to
	// trust. Empty means the normal check against public authorities.
	CertSHA256 string `json:"certSha256,omitempty"`
}

// parseUniFiURL accepts "192.168.1.1", "unifi.example.com:8443" or a full
// https address and returns it as https://host[:port].
func parseUniFiURL(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && (len(host) > 253 || !hostRe.MatchString(host)) {
		return "", false
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return "", false
		}
	}
	return "https://" + strings.ToLower(u.Host), true
}

// unknownCertError means the console was reached, but its certificate is
// neither publicly trusted nor the one confirmed earlier. Nothing was sent.
type unknownCertError struct{ Fingerprint string }

func (e *unknownCertError) Error() string { return "certificate not trusted, confirm it in Settings" }

type unifiStatusError struct {
	Status int
	Code   string
}

func (e *unifiStatusError) Error() string {
	switch e.Code {
	case "api.err.WakeOnLanWirelessClient":
		return "UniFi wakes only wired clients"
	case "api.err.WakeOnLanGatewayOffline":
		return "the UniFi gateway is offline"
	case "api.err.WakeOnLanNetworkUnavailable":
		return "the client's network is not available on the gateway"
	}
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "UniFi refused the API key"
	case http.StatusNotFound:
		return "not found: check the site and UniFi Network " + unifiMinVersion + " or newer"
	case http.StatusTooManyRequests:
		return "UniFi is limiting requests"
	}
	if e.Code != "" {
		return fmt.Sprintf("UniFi answered HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("UniFi answered HTTP %d", e.Status)
}

func (c UniFiConfig) client() *http.Client {
	return &http.Client{
		Timeout: unifiTimeout,
		// The key must not follow a redirect to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				// The check is not skipped, it is done in VerifyConnection: consoles
				// use self-signed certificates, so a confirmed one is accepted too.
				InsecureSkipVerify: true,
				VerifyConnection:   c.verifyCert,
			},
		},
	}
}

func (c UniFiConfig) verifyCert(cs tls.ConnectionState) error {
	leaf := cs.PeerCertificates[0]
	sum := sha256.Sum256(leaf.Raw)
	got := hex.EncodeToString(sum[:])
	if c.CertSHA256 != "" {
		if tokensEqual(got, c.CertSHA256) {
			return nil
		}
		return &unknownCertError{Fingerprint: got}
	}
	u, err := url.Parse(c.URL)
	if err != nil {
		return err
	}
	opts := x509.VerifyOptions{DNSName: u.Hostname(), Intermediates: x509.NewCertPool()}
	for _, crt := range cs.PeerCertificates[1:] {
		opts.Intermediates.AddCert(crt)
	}
	if _, err := leaf.Verify(opts); err != nil {
		return &unknownCertError{Fingerprint: got}
	}
	return nil
}

func (c UniFiConfig) do(ctx context.Context, method, path string, body string) ([]byte, error) {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+"/proxy/network"+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client().Do(req)
	if err != nil {
		var ce *unknownCertError
		if errors.As(err, &ce) {
			return nil, ce
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("cannot reach the console: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, unifiMaxBody))
	if err != nil {
		return nil, fmt.Errorf("cannot reach the console: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var m struct {
			Code string `json:"code"`
			Meta struct {
				Msg string `json:"msg"`
			} `json:"meta"`
		}
		_ = json.Unmarshal(b, &m)
		if m.Code == "" {
			m.Code = m.Meta.Msg
		}
		return nil, &unifiStatusError{Status: res.StatusCode, Code: m.Code}
	}
	return b, nil
}

// Version checks the connection and the key with the official API and returns
// the version of UniFi Network.
func (c UniFiConfig) Version(ctx context.Context) (string, error) {
	b, err := c.do(ctx, http.MethodGet, "/integration/v1/info", "")
	if err != nil {
		return "", err
	}
	var info struct {
		ApplicationVersion string `json:"applicationVersion"`
	}
	if json.Unmarshal(b, &info) != nil || info.ApplicationVersion == "" {
		return "", errors.New("the answer does not come from UniFi Network")
	}
	return info.ApplicationVersion, nil
}

// Wake asks the console to have the gateway send the magic packet inside the
// client's own network. This is the request behind the "Wake Up" button of
// UniFi Network. It is not part of the documented API, so an update of UniFi
// can break it.
func (c UniFiConfig) Wake(ctx context.Context, mac net.HardwareAddr) error {
	_, err := c.do(ctx, http.MethodPost, "/v2/api/site/"+url.PathEscape(c.Site)+"/wake-on-lan/"+mac.String(), "{}")
	return err
}

// versionAtLeast compares versions such as 11.1.58. A version it cannot read
// counts as new enough, the console then answers for itself.
func versionAtLeast(have, want string) bool {
	h, w := strings.Split(have, "."), strings.Split(want, ".")
	for i := range w {
		if i >= len(h) {
			return false
		}
		a, err := strconv.Atoi(h[i])
		if err != nil {
			return true
		}
		b, _ := strconv.Atoi(w[i])
		if a != b {
			return a > b
		}
	}
	return true
}

func (s *Store) UniFi() (UniFiConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.UniFi == nil {
		return UniFiConfig{}, false
	}
	return *s.st.UniFi, true
}

// SetUniFi saves the connection, nil removes it.
func (s *Store) SetUniFi(c *UniFiConfig) error {
	return s.update(func(st *state) error {
		st.UniFi = c
		return nil
	})
}

// wakeUniFi sends one wake request with the saved connection.
func wakeUniFi(ctx context.Context, st *Store, mac net.HardwareAddr) Result {
	r := Result{Method: "unifi"}
	c, ok := st.UniFi()
	if !ok {
		r.Err = "UniFi is not set up"
		return r
	}
	r.To = strings.TrimPrefix(c.URL, "https://")
	if err := c.Wake(ctx, mac); err != nil {
		r.Err = shortErr(err)
		return r
	}
	r.OK = true
	return r
}

type unifiView struct {
	Configured  bool   `json:"configured"`
	URL         string `json:"url"`
	Site        string `json:"site"`
	Fingerprint string `json:"fingerprint"`
	Version     string `json:"version,omitempty"`
}

func viewUniFi(c UniFiConfig, ok bool) unifiView {
	return unifiView{Configured: ok, URL: c.URL, Site: c.Site, Fingerprint: c.CertSHA256}
}

func (s *Server) handleUniFi(w http.ResponseWriter, r *http.Request, _ authInfo) {
	writeJSON(w, http.StatusOK, viewUniFi(s.store.UniFi()))
}

type unifiInput struct {
	URL         string `json:"url"`
	Site        string `json:"site"`
	APIKey      string `json:"apiKey"`
	Fingerprint string `json:"fingerprint"`
}

// handleUniFiSave tests the connection first and saves it only when it works.
func (s *Server) handleUniFiSave(w http.ResponseWriter, r *http.Request, a authInfo) {
	var in unifiInput
	if !decodeJSON(w, r, &in) {
		return
	}
	addr, ok := parseUniFiURL(in.URL)
	if !ok {
		failField(w, bad("invalid_unifi_url", "url"))
		return
	}
	c := UniFiConfig{URL: addr, Site: strings.TrimSpace(in.Site), APIKey: strings.TrimSpace(in.APIKey), CertSHA256: in.Fingerprint}
	if c.Site == "" {
		c.Site = "default"
	}
	if !unifiSiteRe.MatchString(c.Site) {
		failField(w, bad("invalid_unifi_site", "site"))
		return
	}
	if c.CertSHA256 != "" && !unifiPinRe.MatchString(c.CertSHA256) {
		failField(w, bad("bad_request", "fingerprint"))
		return
	}
	if c.APIKey == "" {
		// The saved key is reused only for the address it was entered for.
		if old, ok := s.store.UniFi(); ok && old.URL == c.URL {
			c.APIKey = old.APIKey
		}
	}
	if !unifiKeyRe.MatchString(c.APIKey) {
		failField(w, bad("invalid_unifi_key", "apiKey"))
		return
	}

	version, err := c.Version(r.Context())
	if err != nil {
		var ce *unknownCertError
		var se *unifiStatusError
		switch {
		case errors.As(err, &ce):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "unifi_unknown_cert", "fingerprint": ce.Fingerprint})
		case errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden):
			fail(w, http.StatusBadGateway, "unifi_bad_key")
		default:
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "unifi_unreachable", "detail": shortErr(err)})
		}
		return
	}
	if !versionAtLeast(version, unifiMinVersion) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "unifi_too_old", "detail": version})
		return
	}
	if err := s.store.SetUniFi(&c); err != nil {
		s.storeError(w, err)
		return
	}
	s.events.Add(Event{Kind: "admin", Code: "unifi_changed", User: a.User})
	v := viewUniFi(c, true)
	v.Version = version
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleUniFiDelete(w http.ResponseWriter, r *http.Request, a authInfo) {
	if err := s.store.SetUniFi(nil); err != nil {
		s.storeError(w, err)
		return
	}
	s.events.Add(Event{Kind: "admin", Code: "unifi_removed", User: a.User})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
