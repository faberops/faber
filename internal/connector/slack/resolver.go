package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultSlackAPIBaseURL is the Slack Web API root used for users.info email lookups.
	DefaultSlackAPIBaseURL = "https://slack.com/api"
	defaultSlackAPITimeout = 5 * time.Second
	maxSlackAPIRespBytes   = 64 * 1024
)

// User carries the Slack user identifiers extracted from an interaction callback.
type User struct {
	ID       string `json:"id"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
	Email    string `json:"email,omitempty"`
}

// Identity holds the verified OIDC subject and optional groups resolved for a Slack user.
type Identity struct {
	Subject string
	Email   string
	Groups  []string
}

// SubjectResolver maps a Slack user (by verified email or Slack user ID) to an
// OIDC subject and optional group memberships for TrustPolicy approver checks.
type SubjectResolver interface {
	Resolve(ctx context.Context, user User) (Identity, error)
}

// SubjectMapping binds one Slack user email (or Slack user ID) to an OIDC subject and groups.
type SubjectMapping struct {
	Subject string   `json:"subject"`
	Groups  []string `json:"groups,omitempty"`
}

// StaticSubjectResolver maps Slack emails (case-insensitive) to configured OIDC
// subjects, optionally applying a SubjectPrefix or falling back to verified email.
type StaticSubjectResolver struct {
	ByEmail       map[string]SubjectMapping
	ByUserID      map[string]SubjectMapping
	AllowedDomain string
	SubjectPrefix string
	AllowEmailSub bool
}

// Resolve maps user to an OIDC Identity or returns an error fail-closed.
func (r *StaticSubjectResolver) Resolve(_ context.Context, user User) (Identity, error) {
	if r == nil {
		return Identity{}, errors.New("slack: subject resolver is nil")
	}

	email := strings.ToLower(strings.TrimSpace(user.Email))
	if email != "" && len(r.ByEmail) > 0 {
		for k, mapping := range r.ByEmail {
			if strings.EqualFold(strings.TrimSpace(k), email) {
				sub := strings.TrimSpace(mapping.Subject)
				if sub == "" {
					return Identity{}, fmt.Errorf("slack: empty OIDC subject mapped for %q", email)
				}
				return Identity{
					Subject: sub,
					Email:   email,
					Groups:  append([]string(nil), mapping.Groups...),
				}, nil
			}
		}
	}

	userID := strings.TrimSpace(user.ID)
	if userID != "" && len(r.ByUserID) > 0 {
		if mapping, ok := r.ByUserID[userID]; ok {
			sub := strings.TrimSpace(mapping.Subject)
			if sub == "" {
				return Identity{}, fmt.Errorf("slack: empty OIDC subject mapped for user %q", userID)
			}
			return Identity{
				Subject: sub,
				Email:   email,
				Groups:  append([]string(nil), mapping.Groups...),
			}, nil
		}
	}

	if email != "" && r.AllowEmailSub {
		if dom := strings.ToLower(strings.TrimSpace(r.AllowedDomain)); dom != "" {
			dom = strings.TrimPrefix(dom, "@")
			_, userDomain, hasAt := strings.Cut(email, "@")
			if !hasAt || !strings.EqualFold(userDomain, dom) {
				return Identity{}, fmt.Errorf("slack: user email %q does not match allowed domain %q", email, dom)
			}
		}
		return Identity{
			Subject: strings.TrimSpace(r.SubjectPrefix) + email,
			Email:   email,
		}, nil
	}

	return Identity{}, fmt.Errorf("slack: no OIDC subject mapping found for Slack user %q (email=%q)", userID, email)
}

// APISubjectResolver enriches Slack users missing an inline email by
// querying Slack Web API users.info with a Bot token, then delegates email -> OIDC
// mapping to Downstream.
type APISubjectResolver struct {
	APIBaseURL string
	BotToken   string
	HTTPClient *http.Client
	Downstream SubjectResolver
}

// Resolve ensures user.Email is populated (calling Slack users.info when absent)
// and resolves the email to an OIDC Identity through Downstream.
func (r *APISubjectResolver) Resolve(ctx context.Context, user User) (Identity, error) {
	if r == nil || r.Downstream == nil {
		return Identity{}, errors.New("slack: downstream subject resolver is required")
	}
	if strings.TrimSpace(user.Email) == "" {
		email, err := r.lookupUserEmail(ctx, user.ID)
		if err != nil {
			return Identity{}, err
		}
		user.Email = email
	}
	return r.Downstream.Resolve(ctx, user)
}

func (r *APISubjectResolver) lookupUserEmail(ctx context.Context, userID string) (string, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return "", errors.New("slack: user.id is required to resolve email")
	}
	if strings.TrimSpace(r.BotToken) == "" {
		return "", errors.New("slack: bot token is required to resolve user email via Slack API")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(r.APIBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultSlackAPIBaseURL
	}
	hc := r.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultSlackAPITimeout}
	}

	endpoint := baseURL + "/users.info?user=" + url.QueryEscape(uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("slack: create users.info request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(r.BotToken))

	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("slack: users.info request failed: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSlackAPIRespBytes))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return "", fmt.Errorf("slack: read users.info response: %w", readErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("slack: close users.info response: %w", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("slack: users.info returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		User  struct {
			Profile struct {
				Email string `json:"email"`
			} `json:"profile"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("slack: decode users.info response: %w", err)
	}
	if !parsed.OK {
		return "", fmt.Errorf("slack: users.info error %q", parsed.Error)
	}
	email := strings.TrimSpace(parsed.User.Profile.Email)
	if email == "" {
		return "", fmt.Errorf("slack: user %q has no email in Slack profile", uid)
	}
	return email, nil
}

// ParseEmailSubjectMap parses a comma-separated "email=oidcSubject" map
// (for example from a flag, env var, or Connector.spec.config["emailSubjectMap"]).
func ParseEmailSubjectMap(raw string) map[string]SubjectMapping {
	out := map[string]SubjectMapping{}
	for _, entry := range strings.Split(raw, ",") {
		part := strings.TrimSpace(entry)
		if part == "" {
			continue
		}
		email, subject, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		e := strings.ToLower(strings.TrimSpace(email))
		s := strings.TrimSpace(subject)
		if e != "" && s != "" {
			out[e] = SubjectMapping{Subject: s}
		}
	}
	return out
}
