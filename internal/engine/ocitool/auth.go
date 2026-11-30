package ocitool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type authChallenge struct {
	scheme string
	params map[string]string
}

func parseWWWAuthenticate(headers []string) []authChallenge {
	var out []authChallenge
	for _, raw := range headers {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		scheme, rest, found := strings.Cut(trimmed, " ")
		if !found {
			out = append(out, authChallenge{
				scheme: strings.ToLower(strings.TrimSpace(scheme)),
				params: map[string]string{},
			})
			continue
		}
		out = append(out, authChallenge{
			scheme: strings.ToLower(strings.TrimSpace(scheme)),
			params: parseChallengeParams(rest),
		})
	}
	return out
}

func parseChallengeParams(s string) map[string]string {
	params := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(s[keyStart:i]))
		if i >= n || s[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val string
		if i < n && s[i] == '"' {
			i++ // skip opening quote
			var b strings.Builder
			for i < n {
				if s[i] == '\\' && i+1 < n {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			val = b.String()
		} else {
			valStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[valStart:i])
		}
		if key != "" {
			params[key] = val
		}
	}
	return params
}

type bearerTokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

func (c *Client) exchangeBearerToken(
	ctx context.Context,
	challenge authChallenge,
	creds RegistryCredentials,
) (token string, err error) {
	rawRealm := strings.TrimSpace(challenge.params["realm"])
	if rawRealm == "" {
		return "", errors.New("ocitool: WWW-Authenticate Bearer challenge missing realm")
	}
	realmURL, err := url.Parse(rawRealm)
	if err != nil {
		return "", fmt.Errorf("ocitool: invalid Bearer realm URL: %w", err)
	}
	scheme := strings.ToLower(realmURL.Scheme)
	if realmURL.Host == "" || (scheme != "https" && (!c.usePlainHTTP || scheme != "http")) {
		return "", fmt.Errorf("ocitool: disallowed Bearer realm URL scheme %q", realmURL.Scheme)
	}

	q := realmURL.Query()
	if svc := strings.TrimSpace(challenge.params["service"]); svc != "" && q.Get("service") == "" {
		q.Set("service", svc)
	}
	if scope := strings.TrimSpace(challenge.params["scope"]); scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	}
	realmURL.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realmURL.String(), nil)
	if err != nil {
		return "", sanitizeErr(fmt.Errorf("ocitool: build token request: %w", err), creds.Password, creds.BearerToken)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if creds.Username != "" && creds.Password != "" {
		req.SetBasicAuth(creds.Username, creds.Password)
	}

	// #nosec G704 -- httpClient enforces guardedDialContext SSRF IP checks and HTTPS scheme validation
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", sanitizeErr(fmt.Errorf("ocitool: token exchange failed: %w", err), creds.Password, creds.BearerToken)
	}
	defer func() {
		_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, c.maxResponseBytes))
		closeErr := resp.Body.Close()
		if err == nil {
			if copyErr != nil {
				err = fmt.Errorf("ocitool: drain token response: %w", copyErr)
			} else if closeErr != nil {
				err = fmt.Errorf("ocitool: close token response: %w", closeErr)
			}
		}
	}()

	body, err := readBoundedBody(resp.Body, c.maxResponseBytes)
	if err != nil {
		return "", sanitizeErr(err, creds.Password, creds.BearerToken)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ocitool: token endpoint returned HTTP %d", resp.StatusCode)
	}

	var parsed bearerTokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", errors.New("ocitool: token endpoint returned malformed JSON")
	}
	tok := strings.TrimSpace(parsed.Token)
	if tok == "" {
		tok = strings.TrimSpace(parsed.AccessToken)
	}
	if tok == "" {
		return "", errors.New("ocitool: token endpoint returned empty token")
	}
	return tok, nil
}

func sanitizeErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	replaced := false
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
			replaced = true
		}
	}
	if !replaced {
		return err
	}
	// Preserve sentinel matching for known typed errors without leaking secrets.
	switch {
	case errors.Is(err, ErrPrivateNetworkBlocked):
		return fmt.Errorf("%w: %s", ErrPrivateNetworkBlocked, msg)
	case errors.Is(err, ErrResponseTooLarge):
		return fmt.Errorf("%w: %s", ErrResponseTooLarge, msg)
	default:
		return errors.New(msg)
	}
}
