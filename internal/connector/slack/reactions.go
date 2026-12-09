package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// ReactionEyes is the Slack reaction name for 👀 (run started).
	ReactionEyes = "eyes"
	// ReactionRocket is the Slack reaction name for 🚀 (pull request opened).
	ReactionRocket = "rocket"
	// ReactionThumbsUp is the Slack reaction name for 👍 (finished with nothing to change).
	ReactionThumbsUp = "+1"
	// ReactionConfused is the Slack reaction name for 😕 (run failed).
	ReactionConfused = "confused"
)

// ReactionClient adds emoji reactions to Slack messages via the Web API
// reactions.add method using a bot token.
type ReactionClient struct {
	apiBaseURL string
	botToken   string
	httpClient *http.Client
}

// NewReactionClient constructs a Slack ReactionClient. When apiBaseURL is empty,
// DefaultSlackAPIBaseURL is used.
func NewReactionClient(apiBaseURL, botToken string, httpClient *http.Client) (*ReactionClient, error) {
	token := strings.TrimSpace(botToken)
	if token == "" {
		return nil, errors.New("slack: bot token is required for reactions")
	}
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = DefaultSlackAPIBaseURL
	}
	hc := httpClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultSlackAPITimeout}
	}
	return &ReactionClient{
		apiBaseURL: base,
		botToken:   token,
		httpClient: hc,
	}, nil
}

// AddReaction adds the named reaction emoji to the Slack message identified by
// channel and timestamp. Slack's "already_reacted" response is treated as success.
func (c *ReactionClient) AddReaction(ctx context.Context, channel, timestamp, name string) (err error) {
	ch := strings.TrimSpace(channel)
	ts := strings.TrimSpace(timestamp)
	emoji := strings.Trim(strings.TrimSpace(name), ":")
	if ch == "" {
		return errors.New("slack: reaction channel is required")
	}
	if ts == "" {
		return errors.New("slack: reaction timestamp is required")
	}
	if emoji == "" {
		return errors.New("slack: reaction name is required")
	}

	payload, err := json.Marshal(map[string]string{
		"channel":   ch,
		"timestamp": ts,
		"name":      emoji,
	})
	if err != nil {
		return fmt.Errorf("slack: marshal reactions.add request: %w", err)
	}

	endpoint := c.apiBaseURL + "/reactions.add"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return sanitizeSlackError(fmt.Errorf("slack: build reactions.add request: %w", err), c.botToken)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	// #nosec G704 -- Slack API endpoint is explicitly configured on the Connector or defaults to https://slack.com/api
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return sanitizeSlackError(fmt.Errorf("slack: reactions.add: %w", err), c.botToken)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSlackAPIRespBytes))
	if err != nil {
		return sanitizeSlackError(fmt.Errorf("slack: read reactions.add response: %w", err), c.botToken)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("slack: reactions.add returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("slack: decode reactions.add response: %w", err)
	}
	if !parsed.OK && parsed.Error != "already_reacted" {
		if parsed.Error == "" {
			return errors.New("slack: reactions.add failed")
		}
		return fmt.Errorf("slack: reactions.add failed: %s", parsed.Error)
	}
	return nil
}

func sanitizeSlackError(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "[REDACTED]"))
}
