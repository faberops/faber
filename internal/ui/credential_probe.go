package ui

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

const (
	probeTimeout      = 5 * time.Second
	probeBodyLimit    = 64 * 1024
	probeAuthRequired = "live probes require --auth-mode=oidc or --auth-mode=k8s (Helm: auth.mode)"
)

type credentialProbeResult struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

type credentialProbes struct {
	http   *http.Client
	rate   *rate.Limiter
	active chan struct{}
}

func newCredentialProbes() *credentialProbes {
	hc := connector.NewHTTPClient(probeTimeout)
	// Never forward probe credentials on a redirect, including custom API-key headers.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &credentialProbes{http: hc, rate: rate.NewLimiter(8, 8), active: make(chan struct{}, 4)}
}

func (s *Server) handleCredentialProbe(resource string, obj client.Object, probe func(context.Context, client.Reader, *http.Client) credentialProbeResult) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth.mode == AuthModeNone {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": probeAuthRequired})
			return
		}
		ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
		if ns == "" && len(s.watchNamespaces) == 1 {
			ns = s.watchNamespaces[0]
		}
		name := r.PathValue("name")
		if len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid resource name and namespace are required"})
			return
		}
		if code, message := s.auth.authorizeRead(r.Context(), "get", resource, ns, name); code != 0 {
			s.writeJSON(w, code, map[string]string{"error": message})
			return
		}
		if !s.isWatchedNamespace(ns) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "resource not found"})
			return
		}
		if s.k8sReader == nil {
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Kubernetes resource access is unavailable"})
			return
		}

		select {
		case s.probes.active <- struct{}{}:
			defer func() { <-s.probes.active }()
		default:
			writeProbeRateLimit(s, w)
			return
		}
		queueCtx, cancelQueue := context.WithTimeout(r.Context(), 500*time.Millisecond)
		defer cancelQueue()
		if err := s.probes.rate.Wait(queueCtx); err != nil {
			writeProbeRateLimit(s, w)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), probeTimeout)
		defer cancel()
		key := client.ObjectKey{Namespace: ns, Name: name}
		if err := s.k8sReader.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) {
				s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "resource not found"})
			} else {
				s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not load resource"})
			}
			return
		}
		s.writeJSON(w, http.StatusOK, probe(ctx, s.k8sReader, s.probes.http))
	}
}

func (s *Server) registerCredentialProbeRoutes() {
	s.mux.HandleFunc("POST /api/v1/connectors/{name}/probe", func(w http.ResponseWriter, r *http.Request) {
		var conn faberv1beta1.Connector
		s.handleCredentialProbe("connectors", &conn, func(ctx context.Context, reader client.Reader, hc *http.Client) credentialProbeResult {
			return probeConnector(ctx, reader, hc, &conn)
		})(w, r)
	})
	s.mux.HandleFunc("POST /api/v1/repositories/{name}/probe", func(w http.ResponseWriter, r *http.Request) {
		var repo faberv1beta1.Repository
		s.handleCredentialProbe("repositories", &repo, func(ctx context.Context, reader client.Reader, hc *http.Client) credentialProbeResult {
			if base := repo.Spec.EffectiveForge().BaseURL; base != "" {
				if _, err := connector.ResolveHTTPQueryURL(base, ""); err != nil {
					return credentialProbeResult{"fail", "configure an HTTP(S) forge endpoint without embedded credentials"}
				}
			}
			return classifyCredentialProbe(ctx, forge.ProbeRepository(ctx, reader, &repo, hc))
		})(w, r)
	})
}

func writeProbeRateLimit(s *Server, w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "live probe rate limit reached, retry shortly"})
}

func connectorProbeURL(conn *faberv1beta1.Connector) (string, bool, func(map[string]json.RawMessage) bool, error) {
	base := strings.TrimSpace(conn.Spec.URL)
	switch conn.Spec.Type {
	case faberv1beta1.ConnectorTypeLLM:
		proto := strings.ToLower(strings.TrimSpace(conn.Spec.Config["protocol"]))
		switch proto {
		case "", "openai", "openai-chat", "openai-responses", "anthropic", "anthropic-messages":
		default:
			return "", false, nil, nil
		}
		u, err := url.Parse(base)
		if err != nil {
			return "", false, nil, err
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", false, nil, nil
		}
		path := strings.TrimRight(u.Path, "/")
		for _, suffix := range []string{"/chat/completions", "/messages", "/responses"} {
			path = strings.TrimSuffix(path, suffix)
		}
		u.Path, u.RawPath = path, ""
		query := "/v1/models"
		if strings.HasSuffix(path, "/v1") {
			query = "/models"
		}
		endpoint, err := connector.ResolveHTTPQueryURL(u.String(), query)
		return endpoint, strings.HasPrefix(proto, "anthropic"), func(data map[string]json.RawMessage) bool {
			return strings.HasPrefix(strings.TrimSpace(string(data["data"])), "[")
		}, err
	case faberv1beta1.ConnectorTypeMatrix:
		endpoint, err := connector.ResolveHTTPQueryURL(base, "/_matrix/client/v3/account/whoami")
		return endpoint, false, func(data map[string]json.RawMessage) bool {
			var user string
			return json.Unmarshal(data["user_id"], &user) == nil && user != ""
		}, err
	case faberv1beta1.ConnectorTypeGrafana:
		endpoint, err := connector.ResolveHTTPQueryURL(base, "/api/access-control/user/permissions")
		return endpoint, false, func(data map[string]json.RawMessage) bool { return data != nil }, err
	default:
		return "", false, nil, nil
	}
}

func probeConnector(ctx context.Context, reader client.Reader, hc *http.Client, conn *faberv1beta1.Connector) (result credentialProbeResult) {
	endpoint, anthropic, valid, err := connectorProbeURL(conn)
	if err != nil {
		return credentialProbeResult{"fail", "configure an HTTP(S) connector endpoint without embedded credentials"}
	}
	if valid == nil {
		return credentialProbeResult{"skipped", "no safe credential check for this type"}
	}
	ref := conn.Spec.SecretRef
	if ref == nil {
		return credentialProbeResult{"skipped", "no credential Secret is configured"}
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: conn.Namespace, Name: ref.Name}, &secret); err != nil {
		return credentialProbeResult{"fail", "could not read the referenced credential Secret"}
	}
	token := strings.TrimSpace(string(secret.Data[ref.Key]))
	if token == "" {
		return credentialProbeResult{"fail", "the referenced credential Secret key is missing or empty"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return credentialProbeResult{"fail", "could not build the metadata request"}
	}
	switch {
	case anthropic:
		req.Header.Set("x-api-key", token)
		req.Header.Set("anthropic-version", "2023-06-01")
	case conn.Spec.Type == faberv1beta1.ConnectorTypeGrafana:
		connector.ApplyHTTPAuthorization(req, token)
	default:
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- endpoint is an operator-configured Connector URL, guarded and not redirected
	resp, err := hc.Do(req)
	if err != nil {
		return classifyCredentialProbe(ctx, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && result.Status == "ok" {
			result = classifyCredentialProbe(ctx, err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return probeHTTPFailure(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit+1))
	if err != nil {
		return classifyCredentialProbe(ctx, err)
	}
	var data map[string]json.RawMessage
	if len(body) > probeBodyLimit || json.Unmarshal(body, &data) != nil || !valid(data) {
		return credentialProbeResult{"fail", "endpoint did not return the expected metadata"}
	}
	return classifyCredentialProbe(ctx, nil)
}

// Only fixed messages and HTTP status codes cross the API boundary. Do not
// return or log driver errors, response bodies, endpoint URLs or credentials.
func classifyCredentialProbe(ctx context.Context, err error) credentialProbeResult {
	if err == nil {
		return credentialProbeResult{"ok", "credential accepted by the metadata endpoint"}
	}
	var httpErr *forgetypes.HTTPError
	var certErr *tls.CertificateVerificationError
	var tlsHeaderErr tls.RecordHeaderError
	var caErr x509.UnknownAuthorityError
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return credentialProbeResult{"fail", "probe timed out, check DNS and network egress"}
	case errors.As(err, &httpErr):
		return probeHTTPFailure(httpErr.StatusCode)
	case errors.As(err, &certErr), errors.As(err, &tlsHeaderErr), errors.As(err, &caErr):
		return credentialProbeResult{"fail", "TLS verification failed, check the endpoint certificate and trust roots"}
	case errors.As(err, &dnsErr):
		return credentialProbeResult{"fail", "DNS lookup failed, check the endpoint hostname"}
	case errors.As(err, &netErr):
		return credentialProbeResult{"fail", "network request failed, check DNS, TLS and egress"}
	default:
		return credentialProbeResult{"fail", "credential check failed, check the Secret, endpoint configuration and network access"}
	}
}

func probeHTTPFailure(code int) credentialProbeResult {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return credentialProbeResult{"fail", fmt.Sprintf("credential or access denied (HTTP %d), check the Secret and permissions", code)}
	case http.StatusNotFound:
		return credentialProbeResult{"fail", "metadata endpoint or repository not found (HTTP 404), check the URL and credential permissions"}
	case http.StatusTooManyRequests:
		return credentialProbeResult{"fail", "upstream rate limit reached (HTTP 429), retry later"}
	default:
		return credentialProbeResult{"fail", fmt.Sprintf("metadata request returned HTTP %d, check the endpoint configuration", code)}
	}
}
