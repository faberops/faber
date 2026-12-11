package ui

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// AuthMode selects HTTP API authentication and authorization mode.
type AuthMode string

const (
	// AuthModeNone disables built-in authentication (for clusters behind upstream proxy auth).
	AuthModeNone AuthMode = "none"
	// AuthModeOIDC verifies RS256/ES256 OIDC JWT Bearer tokens against cached JWKS.
	AuthModeOIDC AuthMode = "oidc"
	// AuthModeK8s validates Bearer tokens via Kubernetes TokenReview and authorizes
	// mutations via SubjectAccessReview.
	AuthModeK8s AuthMode = "k8s"
	// AuthModeTrustedProxy extracts verified caller identity from reverse-proxy headers
	// when AuthMode is none and --trusted-proxy-user-header is configured.
	AuthModeTrustedProxy AuthMode = "trusted-proxy"
)

const (
	defaultOIDCUsernameClaim  = "email"
	defaultJWKSRefreshMinWait = 10 * time.Second
	defaultJWKSCacheTTL       = 15 * time.Minute
	maxOIDCResponseBytes      = 1 << 20 // 1 MiB
	minRSAModulusBits         = 2048
)

// AuthConfig configures optional native AuthN and RBAC middleware on ui.Server.
type AuthConfig struct {
	Mode                     AuthMode
	OIDCIssuerURL            string
	OIDCAudience             string
	OIDCJWKSURL              string
	OIDCUsernameClaim        string
	OIDCAllowedGroups        []string
	OIDCMutationGroups       []string
	TrustedProxyUserHeader   string
	TrustedProxyGroupsHeader string
	K8sAuthenticator         K8sAuthenticator
	HTTPClient               *http.Client
	Now                      func() time.Time
	JWKSRefreshMinWait       time.Duration
	Logger                   *slog.Logger
}

// Principal describes a verified caller authenticated by the HTTP middleware.
type Principal struct {
	Subject  string   `json:"subject"`
	Email    string   `json:"email,omitempty"`
	Groups   []string `json:"groups,omitempty"`
	AuthMode AuthMode `json:"authMode"`
}

// HeaderFaberOrigin carries the request channel origin (cli, ui, api, or crd).
const HeaderFaberOrigin = "X-Faber-Origin"

// WhoAmIResponse is returned by GET /api/v1/whoami.
type WhoAmIResponse struct {
	AuthMode         AuthMode `json:"authMode"`
	Authenticated    bool     `json:"authenticated"`
	TrustedProxy     bool     `json:"trustedProxy"`
	FleetRole        string   `json:"fleetRole"`
	Subject          string   `json:"subject,omitempty"`
	Groups           []string `json:"groups,omitempty"`
	WatchNamespaces  []string `json:"watchNamespaces"`
	CatalogSources   []string `json:"catalogSources"`
	UIEnabled        bool     `json:"uiEnabled"`
	UIReadOnly       bool     `json:"uiReadOnly"`
	WebhookDedicated bool     `json:"webhookDedicated"`
}

func parseRequestOrigin(r *http.Request) faberv1beta1.TriggerOrigin {
	if r != nil {
		raw := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderFaberOrigin)))
		switch faberv1beta1.TriggerOrigin(raw) {
		case faberv1beta1.TriggerOriginCLI:
			return faberv1beta1.TriggerOriginCLI
		case faberv1beta1.TriggerOriginUI:
			return faberv1beta1.TriggerOriginUI
		case faberv1beta1.TriggerOriginAPI:
			return faberv1beta1.TriggerOriginAPI
		case faberv1beta1.TriggerOriginCRD:
			return faberv1beta1.TriggerOriginCRD
		}
	}
	return faberv1beta1.TriggerOriginAPI
}

func isMutatingHTTPMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// isPureReadOnlyPostEndpoint reports whether a POST request performs zero
// cluster, store, or Git mutations and is safe in read-only UI mode.
func isPureReadOnlyPostEndpoint(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Method != http.MethodPost {
		return false
	}
	if r.URL.Path == "/api/v1/catalog/render" {
		return true
	}
	for _, base := range []string{"/api/v1/connectors/", "/api/v1/repositories/"} {
		if rest, ok := strings.CutPrefix(r.URL.Path, base); ok {
			name, suffix, found := strings.Cut(rest, "/")
			if found && name != "" && suffix == "probe" {
				return true
			}
		}
	}
	return false
}

type principalContextKey struct{}

// WithPrincipal attaches a verified Principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext extracts a verified Principal from ctx if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	return p, ok
}

// K8sAuthenticator abstracts Kubernetes TokenReview and SubjectAccessReview API calls.
type K8sAuthenticator interface {
	ReviewToken(ctx context.Context, token string) (*authenticationv1.TokenReviewStatus, error)
	CheckAccess(ctx context.Context, spec authorizationv1.SubjectAccessReviewSpec) (bool, string, error)
}

type clientsetK8sAuthenticator struct {
	clientset kubernetes.Interface
}

// NewClientsetK8sAuthenticator wraps a kubernetes.Interface for production
// TokenReview and SubjectAccessReview verification.
func NewClientsetK8sAuthenticator(clientset kubernetes.Interface) K8sAuthenticator {
	if clientset == nil {
		return nil
	}
	return &clientsetK8sAuthenticator{clientset: clientset}
}

func (a *clientsetK8sAuthenticator) ReviewToken(ctx context.Context, token string) (*authenticationv1.TokenReviewStatus, error) {
	review := &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token: token,
		},
	}
	resp, err := a.clientset.AuthenticationV1().TokenReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s token review: %w", err)
	}
	return &resp.Status, nil
}

func (a *clientsetK8sAuthenticator) CheckAccess(ctx context.Context, spec authorizationv1.SubjectAccessReviewSpec) (bool, string, error) {
	sar := &authorizationv1.SubjectAccessReview{
		Spec: spec,
	}
	resp, err := a.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		return false, "", fmt.Errorf("k8s subject access review: %w", err)
	}
	return resp.Status.Allowed, resp.Status.Reason, nil
}

// ParseAuthMode normalizes and validates an --auth-mode value.
func ParseAuthMode(raw string) (AuthMode, error) {
	norm := AuthMode(strings.ToLower(strings.TrimSpace(raw)))
	if norm == "" {
		return AuthModeNone, nil
	}
	switch norm {
	case AuthModeNone, AuthModeOIDC, AuthModeK8s:
		return norm, nil
	default:
		return "", fmt.Errorf("unsupported auth mode %q (expected none, oidc, or k8s)", raw)
	}
}

type cachedJWK struct {
	kid string
	alg string
	key crypto.PublicKey
}

type oidcVerifier struct {
	issuerURL      string
	audience       string
	jwksURL        string
	usernameClaim  string
	httpClient     *http.Client
	now            func() time.Time
	refreshMinWait time.Duration
	logger         *slog.Logger

	refreshMu     sync.Mutex
	discoveredURL string

	mu          sync.RWMutex
	keysByKID   map[string]cachedJWK
	allKeys     []cachedJWK
	lastFetched time.Time
}

func newOIDCVerifier(cfg AuthConfig) (*oidcVerifier, error) {
	issuer := strings.TrimSpace(cfg.OIDCIssuerURL)
	if err := validateAuthHTTPURL(issuer); err != nil {
		return nil, fmt.Errorf("ui auth: oidc issuer URL: %w", err)
	}
	audience := strings.TrimSpace(cfg.OIDCAudience)
	if audience == "" {
		return nil, errors.New("ui auth: oidc audience is required when auth mode is oidc")
	}
	jwksURL := strings.TrimSpace(cfg.OIDCJWKSURL)
	if jwksURL != "" {
		if err := validateAuthHTTPURL(jwksURL); err != nil {
			return nil, fmt.Errorf("ui auth: oidc jwks URL: %w", err)
		}
	}
	claim := strings.TrimSpace(cfg.OIDCUsernameClaim)
	if claim == "" {
		claim = defaultOIDCUsernameClaim
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	minWait := cfg.JWKSRefreshMinWait
	if minWait < 0 {
		minWait = 0
	} else if minWait == 0 && cfg.Now == nil {
		minWait = defaultJWKSRefreshMinWait
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &oidcVerifier{
		issuerURL:      issuer,
		audience:       audience,
		jwksURL:        jwksURL,
		usernameClaim:  claim,
		httpClient:     hc,
		now:            nowFn,
		refreshMinWait: minWait,
		logger:         logger,
		keysByKID:      make(map[string]cachedJWK),
	}, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

func (v *oidcVerifier) Verify(ctx context.Context, rawToken string) (Principal, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Principal{}, errors.New("malformed JWT")
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Principal{}, errors.New("invalid JWT header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return Principal{}, errors.New("invalid JWT header JSON")
	}
	switch hdr.Alg {
	case "RS256", "ES256":
	default:
		return Principal{}, fmt.Errorf("unsupported JWT alg %q", hdr.Alg)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Principal{}, errors.New("invalid JWT signature encoding")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Principal{}, errors.New("invalid JWT payload encoding")
	}
	dec := json.NewDecoder(strings.NewReader(string(payloadBytes)))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		return Principal{}, errors.New("invalid JWT payload JSON")
	}

	pubKey, err := v.resolveKey(ctx, hdr.Kid, hdr.Alg)
	if err != nil {
		return Principal{}, err
	}

	signingInput := []byte(parts[0] + "." + parts[1])
	if err := verifyJWTSignature(hdr.Alg, pubKey, signingInput, sigBytes); err != nil {
		return Principal{}, err
	}

	return v.validateClaims(claims)
}

func (v *oidcVerifier) resolveKey(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	if key, ok := v.lookupCachedKey(kid, alg); ok {
		return key, nil
	}
	if err := v.refreshJWKS(ctx, kid != ""); err != nil {
		return nil, err
	}
	if key, ok := v.lookupCachedKey(kid, alg); ok {
		return key, nil
	}
	return nil, fmt.Errorf("signing key not found for kid %q and alg %q", kid, alg)
}

func (v *oidcVerifier) lookupCachedKey(kid, alg string) (crypto.PublicKey, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	if !v.lastFetched.IsZero() && v.now().Sub(v.lastFetched) > defaultJWKSCacheTTL {
		return nil, false
	}

	if kid != "" {
		entry, ok := v.keysByKID[kid]
		if !ok {
			return nil, false
		}
		if entry.alg != "" && entry.alg != alg {
			return nil, false
		}
		if !keyMatchesAlg(entry.key, alg) {
			return nil, false
		}
		return entry.key, true
	}

	var matched []crypto.PublicKey
	for _, entry := range v.allKeys {
		if entry.alg != "" && entry.alg != alg {
			continue
		}
		if keyMatchesAlg(entry.key, alg) {
			matched = append(matched, entry.key)
		}
	}
	if len(matched) == 1 {
		return matched[0], true
	}
	return nil, false
}

func (v *oidcVerifier) refreshJWKS(ctx context.Context, unknownKID bool) error {
	// Serialize fetches without blocking readers of the current key set.
	v.refreshMu.Lock()
	defer v.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	now := v.now()
	v.mu.RLock()
	inCooldown := !v.lastFetched.IsZero() && now.Sub(v.lastFetched) < v.refreshMinWait
	hasKeys := len(v.allKeys) > 0
	v.mu.RUnlock()
	if inCooldown {
		if !unknownKID {
			return nil
		}
		if hasKeys {
			return errors.New("unknown signing key id")
		}
	}

	jwksURL := v.jwksURL
	if jwksURL == "" {
		jwksURL = v.discoveredURL
	}
	if jwksURL == "" {
		discovered, err := v.discoverJWKSURL(ctx)
		if err != nil {
			return err
		}
		v.discoveredURL = discovered
		jwksURL = discovered
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return fmt.Errorf("build jwks request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- JWKS URL is operator-configured or discovered from operator-configured OIDC issuer
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch jwks: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			v.logger.Warn("close jwks response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read jwks response: %w", err)
	}
	if len(body) > maxOIDCResponseBytes {
		return errors.New("jwks response exceeds 1 MiB limit")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks endpoint returned HTTP %d", resp.StatusCode)
	}

	var doc struct {
		Keys []jwkRaw `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("decode jwks json: %w", err)
	}

	byKID := make(map[string]cachedJWK, len(doc.Keys))
	all := make([]cachedJWK, 0, len(doc.Keys))
	for _, raw := range doc.Keys {
		if raw.Use != "" && raw.Use != "sig" {
			continue
		}
		pub, parseErr := parseJWKPublicKey(raw)
		if parseErr != nil {
			continue
		}
		entry := cachedJWK{
			kid: raw.Kid,
			alg: raw.Alg,
			key: pub,
		}
		all = append(all, entry)
		if raw.Kid != "" {
			byKID[raw.Kid] = entry
		}
	}
	if len(all) == 0 {
		return errors.New("jwks contains no supported RS256/ES256 signing keys")
	}

	v.mu.Lock()
	v.keysByKID = byKID
	v.allKeys = all
	v.lastFetched = now
	v.mu.Unlock()
	return nil
}

func (v *oidcVerifier) discoverJWKSURL(ctx context.Context) (string, error) {
	discoveryURL := strings.TrimRight(v.issuerURL, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return "", fmt.Errorf("build oidc discovery request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- OIDC discovery URL is derived from operator-configured --oidc-issuer-url
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch oidc discovery: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			v.logger.Warn("close oidc discovery response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("read oidc discovery response: %w", err)
	}
	if len(body) > maxOIDCResponseBytes {
		return "", errors.New("oidc discovery response exceeds 1 MiB limit")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oidc discovery endpoint returned HTTP %d", resp.StatusCode)
	}

	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", fmt.Errorf("decode oidc discovery json: %w", err)
	}
	docIssuer := strings.TrimRight(strings.TrimSpace(doc.Issuer), "/")
	expectedIssuer := strings.TrimRight(strings.TrimSpace(v.issuerURL), "/")
	if docIssuer == "" || docIssuer != expectedIssuer {
		return "", fmt.Errorf("oidc discovery issuer %q does not match configured issuer %q", doc.Issuer, v.issuerURL)
	}
	jwksURI := strings.TrimSpace(doc.JWKSURI)
	if err := validateAuthHTTPURL(jwksURI); err != nil {
		return "", fmt.Errorf("oidc discovery jwks_uri: %w", err)
	}
	return jwksURI, nil
}

type jwkRaw struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	// RSA fields
	N string `json:"n"`
	E string `json:"e"`
	// EC fields
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func parseJWKPublicKey(raw jwkRaw) (crypto.PublicKey, error) {
	switch raw.Kty {
	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(raw.N)
		if err != nil || len(nBytes) == 0 {
			return nil, errors.New("invalid RSA modulus")
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(raw.E)
		if err != nil || len(eBytes) == 0 {
			return nil, errors.New("invalid RSA exponent")
		}
		n := new(big.Int).SetBytes(nBytes)
		eBig := new(big.Int).SetBytes(eBytes)
		if n.Sign() <= 0 || !eBig.IsInt64() {
			return nil, errors.New("invalid RSA key parameters")
		}
		if n.BitLen() < minRSAModulusBits {
			return nil, fmt.Errorf("RSA key modulus %d bits is below minimum %d bits", n.BitLen(), minRSAModulusBits)
		}
		eVal := eBig.Int64()
		if eVal < 3 || eVal > math.MaxInt32 {
			return nil, errors.New("RSA exponent out of bounds")
		}
		return &rsa.PublicKey{N: n, E: int(eVal)}, nil

	case "EC":
		if raw.Crv != "P-256" {
			return nil, fmt.Errorf("unsupported EC curve %q", raw.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(raw.X)
		if err != nil || len(xBytes) == 0 || len(xBytes) > 32 {
			return nil, errors.New("invalid EC x coordinate")
		}
		yBytes, err := base64.RawURLEncoding.DecodeString(raw.Y)
		if err != nil || len(yBytes) == 0 || len(yBytes) > 32 {
			return nil, errors.New("invalid EC y coordinate")
		}
		uncompressed := make([]byte, 65)
		uncompressed[0] = 0x04
		copy(uncompressed[1+32-len(xBytes):33], xBytes)
		copy(uncompressed[33+32-len(yBytes):65], yBytes)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
		if err != nil {
			return nil, fmt.Errorf("invalid P-256 EC public key: %w", err)
		}
		return pub, nil

	default:
		return nil, fmt.Errorf("unsupported JWK kty %q", raw.Kty)
	}
}

func keyMatchesAlg(pub crypto.PublicKey, alg string) bool {
	switch alg {
	case "RS256":
		_, ok := pub.(*rsa.PublicKey)
		return ok
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		return ok && ecPub.Curve == elliptic.P256()
	default:
		return false
	}
}

func verifyJWTSignature(alg string, pub crypto.PublicKey, signingInput, sig []byte) error {
	digest := sha256.Sum256(signingInput)
	switch alg {
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("JWT alg RS256 requires RSA public key")
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], sig); err != nil {
			return errors.New("invalid RS256 signature")
		}
		return nil
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok || ecPub.Curve != elliptic.P256() {
			return errors.New("JWT alg ES256 requires P-256 ECDSA public key")
		}
		if len(sig) != 64 {
			return errors.New("invalid ES256 signature length")
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		if !ecdsa.Verify(ecPub, digest[:], r, s) {
			return errors.New("invalid ES256 signature")
		}
		return nil
	default:
		return fmt.Errorf("unsupported JWT alg %q", alg)
	}
}

func stringClaim(claims map[string]any, key string) string {
	val, ok := claims[key]
	if !ok {
		return ""
	}
	s, ok := val.(string)
	if !ok {
		return ""
	}
	return s
}

func (v *oidcVerifier) validateClaims(claims map[string]any) (Principal, error) {
	now := v.now().UTC()

	iss := stringClaim(claims, "iss")
	if strings.TrimSpace(iss) == "" || iss != v.issuerURL {
		return Principal{}, errors.New("invalid JWT issuer")
	}

	if !matchesAudience(claims["aud"], v.audience) {
		return Principal{}, errors.New("invalid JWT audience")
	}

	expTime, ok := parseNumericDate(claims["exp"])
	if !ok {
		return Principal{}, errors.New("missing or invalid JWT exp claim")
	}
	if !now.Before(expTime) {
		return Principal{}, errors.New("JWT token expired")
	}

	if rawNBF, hasNBF := claims["nbf"]; hasNBF {
		nbfTime, validNBF := parseNumericDate(rawNBF)
		if !validNBF {
			return Principal{}, errors.New("invalid JWT nbf claim")
		}
		if now.Before(nbfTime) {
			return Principal{}, errors.New("JWT token not yet valid")
		}
	}

	sub := strings.TrimSpace(stringClaim(claims, "sub"))
	email := strings.TrimSpace(stringClaim(claims, "email"))

	subject := ""
	if v.usernameClaim != "" {
		subject = strings.TrimSpace(stringClaim(claims, v.usernameClaim))
	}
	if subject == "" {
		subject = sub
	}
	if subject == "" {
		return Principal{}, errors.New("JWT missing subject and username claim")
	}

	groups := parseStringSliceClaim(claims["groups"])
	return Principal{
		Subject:  subject,
		Email:    email,
		Groups:   groups,
		AuthMode: AuthModeOIDC,
	}, nil
}

func matchesAudience(raw any, expected string) bool {
	switch tv := raw.(type) {
	case string:
		return tv == expected
	case []any:
		for _, item := range tv {
			if s, ok := item.(string); ok && s == expected {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func parseNumericDate(raw any) (time.Time, bool) {
	switch tv := raw.(type) {
	case json.Number:
		if i, err := tv.Int64(); err == nil {
			return time.Unix(i, 0).UTC(), true
		}
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			sec, frac := math.Modf(f)
			return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
		}
		return time.Time{}, false
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) {
			return time.Time{}, false
		}
		sec, frac := math.Modf(tv)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
	case int64:
		return time.Unix(tv, 0).UTC(), true
	default:
		return time.Time{}, false
	}
}

func parseStringSliceClaim(raw any) []string {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validateAuthHTTPURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("must be a valid http or https URL")
	}
	return nil
}

type authController struct {
	mode                     AuthMode
	oidc                     *oidcVerifier
	oidcAllowedGroups        map[string]struct{}
	oidcMutationGroups       map[string]struct{}
	trustedProxyUserHeader   string
	trustedProxyGroupsHeader string
	k8s                      K8sAuthenticator
	logger                   *slog.Logger
}

func newAuthController(cfg AuthConfig) (*authController, error) {
	mode, err := ParseAuthMode(string(cfg.Mode))
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	userHeader := strings.TrimSpace(cfg.TrustedProxyUserHeader)
	if userHeader != "" {
		userHeader = http.CanonicalHeaderKey(userHeader)
	}
	groupsHeader := strings.TrimSpace(cfg.TrustedProxyGroupsHeader)
	if groupsHeader != "" {
		groupsHeader = http.CanonicalHeaderKey(groupsHeader)
	}
	ac := &authController{
		mode:                     mode,
		oidcAllowedGroups:        normalizeGroupSet(cfg.OIDCAllowedGroups),
		oidcMutationGroups:       normalizeGroupSet(cfg.OIDCMutationGroups),
		trustedProxyUserHeader:   userHeader,
		trustedProxyGroupsHeader: groupsHeader,
		logger:                   logger,
	}
	switch mode {
	case AuthModeNone:
		return ac, nil
	case AuthModeOIDC:
		ver, err := newOIDCVerifier(cfg)
		if err != nil {
			return nil, err
		}
		ac.oidc = ver
		return ac, nil
	case AuthModeK8s:
		if cfg.K8sAuthenticator == nil {
			return nil, errors.New("ui auth: K8sAuthenticator is required when auth mode is k8s")
		}
		ac.k8s = cfg.K8sAuthenticator
		return ac, nil
	default:
		return nil, fmt.Errorf("unsupported auth mode %q", mode)
	}
}

func (a *authController) hasTrustedProxy() bool {
	return a != nil && a.mode == AuthModeNone && a.trustedProxyUserHeader != ""
}

func (a *authController) enforcesVerifiedIdentity() bool {
	return a != nil && (a.mode != AuthModeNone || a.trustedProxyUserHeader != "")
}

func (a *authController) extractTrustedProxyPrincipal(r *http.Request) (Principal, bool) {
	if !a.hasTrustedProxy() || r == nil {
		return Principal{}, false
	}
	subject := strings.TrimSpace(r.Header.Get(a.trustedProxyUserHeader))
	if subject == "" {
		return Principal{}, false
	}
	var groups []string
	if a.trustedProxyGroupsHeader != "" {
		for _, hdrVal := range r.Header.Values(a.trustedProxyGroupsHeader) {
			for _, part := range strings.Split(hdrVal, ",") {
				if g := strings.TrimSpace(part); g != "" {
					groups = append(groups, g)
				}
			}
		}
	}
	email := ""
	if strings.Contains(subject, "@") {
		email = subject
	}
	return Principal{
		Subject:  subject,
		Email:    email,
		Groups:   groups,
		AuthMode: AuthModeTrustedProxy,
	}, true
}

func normalizeGroupSet(groups []string) map[string]struct{} {
	out := make(map[string]struct{}, len(groups))
	for _, raw := range groups {
		for _, part := range strings.Split(raw, ",") {
			if g := strings.TrimSpace(part); g != "" {
				out[g] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasMatchingGroup(userGroups []string, allowed map[string]struct{}) bool {
	for _, g := range userGroups {
		if _, ok := allowed[strings.TrimSpace(g)]; ok {
			return true
		}
	}
	return false
}

func (a *authController) middleware(next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	if a.mode == AuthModeNone {
		if a.trustedProxyUserHeader == "" {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if principal, ok := a.extractTrustedProxyPrincipal(r); ok {
				next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
				return
			}
			if !isUnauthenticatedRequest(r) && isMutatingHTTPMethod(r.Method) && !isPureReadOnlyPostEndpoint(r) {
				a.writeAuthError(w, http.StatusUnauthorized, "missing trusted proxy user header")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUnauthenticatedRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		token, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			a.writeAuthError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}

		var (
			principal Principal
			err       error
		)
		switch a.mode {
		case AuthModeOIDC:
			principal, err = a.oidc.Verify(r.Context(), token)
		case AuthModeK8s:
			principal, err = a.verifyK8sToken(r.Context(), token)
		default:
			err = errors.New("unsupported auth mode")
		}
		if err != nil {
			a.logger.Warn("http authentication failed",
				slog.String("auth_mode", string(a.mode)),
				slog.String("path", r.URL.Path),
				slog.Any("error", err),
			)
			a.writeAuthError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
	})
}

func (a *authController) verifyK8sToken(ctx context.Context, token string) (Principal, error) {
	status, err := a.k8s.ReviewToken(ctx, token)
	if err != nil {
		return Principal{}, err
	}
	if status == nil || !status.Authenticated {
		return Principal{}, errors.New("token not authenticated")
	}
	subject := strings.TrimSpace(status.User.Username)
	if subject == "" {
		subject = strings.TrimSpace(status.User.UID)
	}
	if subject == "" {
		return Principal{}, errors.New("token review returned empty username")
	}
	return Principal{
		Subject:  subject,
		Groups:   append([]string(nil), status.User.Groups...),
		AuthMode: AuthModeK8s,
	}, nil
}

// authorizeRead enforces Kubernetes SubjectAccessReview in k8s mode and
// optional OIDCAllowedGroups/OIDCMutationGroups RBAC in oidc mode for read endpoints.
// Returns (statusCode, errMsg) where statusCode == 0 means authorized.
func (a *authController) authorizeRead(ctx context.Context, verb, resource, namespace, resourceName string) (int, string) {
	if a == nil || a.mode == AuthModeNone {
		return 0, ""
	}
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.Subject == "" {
		return http.StatusUnauthorized, "unauthorized"
	}
	switch a.mode {
	case AuthModeOIDC:
		if len(a.oidcAllowedGroups) == 0 {
			return 0, ""
		}
		if hasMatchingGroup(principal.Groups, a.oidcAllowedGroups) || hasMatchingGroup(principal.Groups, a.oidcMutationGroups) {
			return 0, ""
		}
		a.logger.Warn("oidc group RBAC denied read",
			slog.String("subject", principal.Subject),
			slog.String("resource", resource),
			slog.String("verb", verb),
		)
		return http.StatusForbidden, "forbidden"
	case AuthModeK8s:
		return a.checkK8sSAR(ctx, principal, verb, resource, namespace, resourceName)
	default:
		return http.StatusUnauthorized, "unauthorized"
	}
}

// authorizeMutation enforces Kubernetes SubjectAccessReview in k8s mode and
// optional OIDCMutationGroups/OIDCAllowedGroups RBAC in oidc mode for mutations.
// Returns (statusCode, errMsg) where statusCode == 0 means authorized.
func (a *authController) authorizeMutation(ctx context.Context, verb, namespace, resourceName string) (int, string) {
	if a == nil {
		return 0, ""
	}
	if a.mode == AuthModeNone {
		if a.trustedProxyUserHeader != "" {
			principal, ok := PrincipalFromContext(ctx)
			if !ok || strings.TrimSpace(principal.Subject) == "" {
				return http.StatusUnauthorized, "missing trusted proxy user header"
			}
		}
		return 0, ""
	}
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.Subject == "" {
		return http.StatusUnauthorized, "unauthorized"
	}
	switch a.mode {
	case AuthModeOIDC:
		if len(a.oidcMutationGroups) > 0 {
			if !hasMatchingGroup(principal.Groups, a.oidcMutationGroups) {
				a.logger.Warn("oidc group RBAC denied mutation",
					slog.String("subject", principal.Subject),
					slog.String("verb", verb),
				)
				return http.StatusForbidden, "forbidden"
			}
			return 0, ""
		}
		if len(a.oidcAllowedGroups) > 0 && !hasMatchingGroup(principal.Groups, a.oidcAllowedGroups) {
			a.logger.Warn("oidc group RBAC denied mutation",
				slog.String("subject", principal.Subject),
				slog.String("verb", verb),
			)
			return http.StatusForbidden, "forbidden"
		}
		return 0, ""
	case AuthModeK8s:
		return a.checkK8sSAR(ctx, principal, verb, "automationruns", namespace, resourceName)
	default:
		return http.StatusUnauthorized, "unauthorized"
	}
}

func (a *authController) checkK8sSAR(ctx context.Context, principal Principal, verb, resource, namespace, resourceName string) (int, string) {
	allowed, reason, err := a.k8s.CheckAccess(ctx, authorizationv1.SubjectAccessReviewSpec{
		User:   principal.Subject,
		Groups: principal.Groups,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: namespace,
			Verb:      verb,
			Group:     faberv1beta1.GroupVersion.Group,
			Version:   faberv1beta1.GroupVersion.Version,
			Resource:  resource,
			Name:      resourceName,
		},
	})
	if err != nil {
		a.logger.Error("kubernetes SubjectAccessReview failed",
			slog.String("subject", principal.Subject),
			slog.String("namespace", namespace),
			slog.String("resource", resource),
			slog.String("verb", verb),
			slog.Any("error", err),
		)
		return http.StatusInternalServerError, "authorization check failed"
	}
	if !allowed {
		a.logger.Warn("kubernetes SubjectAccessReview denied access",
			slog.String("subject", principal.Subject),
			slog.String("namespace", namespace),
			slog.String("resource", resource),
			slog.String("verb", verb),
			slog.String("reason", reason),
		)
		if strings.TrimSpace(reason) != "" {
			return http.StatusForbidden, "forbidden: " + strings.TrimSpace(reason)
		}
		return http.StatusForbidden, "forbidden"
	}
	return 0, ""
}

func isUnauthenticatedRequest(r *http.Request) bool {
	p := r.URL.Path
	switch p {
	case "/healthz", "/readyz", "/api/v1/health", "/metrics":
		return true
	}
	// Webhooks carry their own per-policy HMAC/Bearer authentication.
	if strings.HasPrefix(p, "/webhooks/") {
		return true
	}
	// Federated Fleet spoke endpoints authenticate exclusively via spoke Bearer tokens.
	if p == "/api/v1/fleet/ingest" || (strings.HasPrefix(p, "/api/v1/fleet/commands/") && strings.HasSuffix(p, "/ack")) {
		return true
	}
	// Everything else, including the API, MCP and OpenAPI, requires auth. The
	// controller no longer serves a browser shell, Proba ships it separately.
	return false
}

func extractBearerToken(header string) (string, bool) {
	trimmed := strings.TrimSpace(header)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:7], "bearer ") {
		return "", false
	}
	token := strings.TrimSpace(trimmed[7:])
	if token == "" {
		return "", false
	}
	return token, true
}

func (a *authController) writeAuthError(w http.ResponseWriter, status int, msg string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="faber"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": msg}); err != nil {
		a.logger.Warn("encode auth error response failed", slog.Any("error", err))
	}
}
