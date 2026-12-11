package connector

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewHTTPClient bounds connector HTTP calls and prevents forwarding credentials across origins.
func NewHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("connector: stopped after 5 redirects")
			}
			if req.URL == nil || req.URL.User != nil {
				return errors.New("connector: redirect URL must not contain userinfo")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("connector: disallowed redirect scheme %q", req.URL.Scheme)
			}
			if scheme == "http" && len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") {
				return errors.New("connector: redirect cannot downgrade HTTPS to HTTP")
			}
			if crossedOrigin(req.URL, via) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
				req.Header.Del("X-Api-Key")
			}
			return nil
		},
	}
}

func crossedOrigin(next *url.URL, via []*http.Request) bool {
	nextOrigin := canonicalOrigin(next)
	for _, prev := range via {
		if prev == nil || prev.URL == nil {
			continue
		}
		if canonicalOrigin(prev.URL) != nextOrigin {
			return true
		}
	}
	return false
}

func canonicalOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

// ApplyHTTPAuthorization applies an explicit scheme or defaults to Bearer.
func ApplyHTTPAuthorization(req *http.Request, secretVal string) {
	trimmed := strings.TrimSpace(secretVal)
	if trimmed == "" {
		return
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") || strings.HasPrefix(lower, "token ") {
		req.Header.Set("Authorization", trimmed)
		return
	}
	req.Header.Set("Authorization", "Bearer "+trimmed)
}
