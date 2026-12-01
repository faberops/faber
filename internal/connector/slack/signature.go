// Package slack implements Slack interactive approval webhook verification,
// Slack-email-to-OIDC subject resolution, TrustPolicy approver enforcement,
// and atomic quorum vote recording against internal/store.
package slack

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// HeaderSlackSignature is Slack's HMAC-SHA256 request signature header.
	HeaderSlackSignature = "X-Slack-Signature"
	// HeaderSlackRequestTimestamp is Slack's Unix epoch seconds timestamp header.
	HeaderSlackRequestTimestamp = "X-Slack-Request-Timestamp"
	// DefaultMaxReplayWindow is Slack's recommended 5-minute replay protection window.
	DefaultMaxReplayWindow = 5 * time.Minute
)

// Sentinel errors returned by VerifyRequestSignature when verification fails closed.
var (
	ErrMissingSigningSecret = errors.New("slack: signing secret is not configured")
	ErrMissingSignature     = errors.New("slack: missing X-Slack-Signature header")
	ErrMissingTimestamp     = errors.New("slack: missing X-Slack-Request-Timestamp header")
	ErrInvalidTimestamp     = errors.New("slack: malformed X-Slack-Request-Timestamp header")
	ErrTimestampReplayed    = errors.New("slack: request timestamp outside replay window")
	ErrInvalidSignature     = errors.New("slack: invalid X-Slack-Signature")
)

// SignRequest computes Slack v0 HMAC-SHA256 headers for body at timestamp.
func SignRequest(signingSecret []byte, timestamp int64, body []byte) (timestampHeader, signatureHeader string) {
	tsStr := strconv.FormatInt(timestamp, 10)
	mac := hmac.New(sha256.New, signingSecret)
	_, _ = mac.Write([]byte("v0:"))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write(body)
	return tsStr, "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyRequestSignature enforces Slack's v0 HMAC-SHA256 signature and 5-minute
// replay window fail-closed.
func VerifyRequestSignature(
	signingSecret []byte,
	timestampHeader string,
	signatureHeader string,
	body []byte,
	now time.Time,
	maxReplayWindow time.Duration,
) error {
	if len(signingSecret) == 0 {
		return ErrMissingSigningSecret
	}
	tsRaw := strings.TrimSpace(timestampHeader)
	if tsRaw == "" {
		return ErrMissingTimestamp
	}
	sigRaw := strings.TrimSpace(signatureHeader)
	if sigRaw == "" {
		return ErrMissingSignature
	}

	tsSec, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil || tsSec <= 0 {
		return ErrInvalidTimestamp
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if maxReplayWindow <= 0 {
		maxReplayWindow = DefaultMaxReplayWindow
	}

	delta := now.UTC().Sub(time.Unix(tsSec, 0).UTC())
	if delta < 0 {
		delta = -delta
	}
	if delta > maxReplayWindow {
		return fmt.Errorf("%w: skew %s exceeds %s", ErrTimestampReplayed, delta.Truncate(time.Second), maxReplayWindow)
	}

	hexPart, ok := strings.CutPrefix(sigRaw, "v0=")
	if !ok || len(hexPart) != 64 {
		return ErrInvalidSignature
	}
	provided, err := hex.DecodeString(hexPart)
	if err != nil {
		return ErrInvalidSignature
	}

	mac := hmac.New(sha256.New, signingSecret)
	_, _ = mac.Write([]byte("v0:"))
	_, _ = mac.Write([]byte(tsRaw))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)

	if !hmac.Equal(provided, expected) {
		return ErrInvalidSignature
	}
	return nil
}
