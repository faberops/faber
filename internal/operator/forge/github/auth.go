package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

const (
	githubAPIVersion = "2022-11-28"
	jwtSkew          = 60 * time.Second
	jwtLifetime      = 9 * time.Minute
)

// ParseRSAPrivateKey parses a PKCS#1 or PKCS#8 PEM-encoded RSA private key.
func ParseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(bytes.TrimSpace(pemBytes))
	if block == nil {
		return nil, errors.New("github: invalid PEM private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github: parse RSA private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github: private key is not RSA")
	}
	return rsaKey, nil
}

// MintAppJWT generates an RS256-signed GitHub App JWT valid for 9 minutes.
func MintAppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	if appID <= 0 {
		return "", errors.New("github: appID must be positive")
	}
	if key == nil {
		return "", errors.New("github: RSA private key is required")
	}

	headerBytes, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	if err != nil {
		return "", fmt.Errorf("github: marshal jwt header: %w", err)
	}
	claimsBytes, err := json.Marshal(map[string]any{
		"iat": now.UTC().Add(-jwtSkew).Unix(),
		"exp": now.UTC().Add(jwtLifetime).Unix(),
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", fmt.Errorf("github: marshal jwt claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("github: sign RS256 app jwt: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// MintInstallationToken exchanges a fresh RS256 App JWT for a 1-hour installation
// access token scoped optionally to a single repository, or returns the configured
// static bearer token in PAT quickstart mode. The returned token is never logged
// and must never be passed into untrusted sandboxes.
func (c *Client) MintInstallationToken(ctx context.Context, repo string) (token string, expiresAt time.Time, err error) {
	if c.staticToken != "" {
		return c.staticToken, time.Time{}, nil
	}
	appJWT, err := MintAppJWT(c.appID, c.privateKey, c.now())
	if err != nil {
		return "", time.Time{}, err
	}

	var reqBody io.Reader
	if strings.TrimSpace(repo) != "" {
		payload, marshalErr := json.Marshal(map[string]any{
			"repositories": []string{strings.TrimSpace(repo)},
		})
		if marshalErr != nil {
			return "", time.Time{}, fmt.Errorf("github: encode installation token request: %w", marshalErr)
		}
		reqBody = bytes.NewReader(payload)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.apiBaseURL, c.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reqBody)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github: build installation token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github: request installation token: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github: read installation token response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", time.Time{}, &forgetypes.HTTPError{Provider: "github", Operation: "installation token exchange", StatusCode: resp.StatusCode}
	}

	var parsed struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", time.Time{}, fmt.Errorf("github: decode installation token response: %w", err)
	}
	if strings.TrimSpace(parsed.Token) == "" {
		return "", time.Time{}, errors.New("github: installation token response contained empty token")
	}
	return parsed.Token, parsed.ExpiresAt, nil
}
