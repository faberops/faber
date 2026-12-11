package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MatrixConfig configures the Matrix Client-Server API v3 notification sink.
type MatrixConfig struct {
	Name          string
	HomeserverURL string
	RoomID        string
	AccessToken   string
	HTTPClient    *http.Client
}

// MatrixSink sends formatted m.room.message events via Matrix Client-Server API v3.
type MatrixSink struct {
	name          string
	homeserverURL string
	roomID        string
	accessToken   string
	httpClient    *http.Client
}

// NewMatrixSink constructs a MatrixSink.
func NewMatrixSink(cfg MatrixConfig) (*MatrixSink, error) {
	homeserver := strings.TrimRight(strings.TrimSpace(cfg.HomeserverURL), "/")
	if homeserver == "" {
		return nil, fmt.Errorf("notify: matrix homeserver URL is required")
	}
	roomID := strings.TrimSpace(cfg.RoomID)
	if roomID == "" {
		return nil, fmt.Errorf("notify: matrix roomId is required")
	}
	token := strings.TrimSpace(cfg.AccessToken)
	if token == "" {
		return nil, fmt.Errorf("notify: matrix access token is required")
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = string(SinkTypeMatrix)
	}
	return &MatrixSink{
		name:          name,
		homeserverURL: homeserver,
		roomID:        roomID,
		accessToken:   token,
		httpClient:    cfg.HTTPClient,
	}, nil
}

// Name returns the configured sink name.
func (s *MatrixSink) Name() string {
	return s.name
}

// Type returns SinkTypeMatrix.
func (s *MatrixSink) Type() SinkType {
	return SinkTypeMatrix
}

// MatrixTxnID derives a deterministic Matrix transaction identifier for an event and run.
func MatrixTxnID(msg Notification) string {
	var key strings.Builder
	key.WriteString(strings.TrimSpace(msg.Event))
	key.WriteByte('|')
	if id := strings.TrimSpace(msg.RunID); id != "" {
		key.WriteString(id)
	} else {
		key.WriteString(strings.TrimSpace(msg.Policy))
		key.WriteByte('|')
		key.WriteString(strings.TrimSpace(msg.RunName))
		if !msg.Timestamp.IsZero() {
			key.WriteByte('|')
			key.WriteString(msg.Timestamp.UTC().Format(time.RFC3339))
		}
	}
	if rule, ok := msg.Details["ruleName"].(string); ok && strings.TrimSpace(rule) != "" {
		key.WriteByte('|')
		key.WriteString(strings.TrimSpace(rule))
	}
	sum := sha256.Sum256([]byte(key.String()))
	return "faber-" + hex.EncodeToString(sum[:16])
}

type matrixMessagePayload struct {
	MsgType       string `json:"msgtype"`
	Body          string `json:"body"`
	Format        string `json:"format"`
	FormattedBody string `json:"formatted_body"`
}

// Send delivers msg to the configured Matrix room using a deterministic PUT txnId.
func (s *MatrixSink) Send(ctx context.Context, msg Notification) error {
	txnID := MatrixTxnID(msg)
	endpoint := fmt.Sprintf(
		"%s/_matrix/client/v3/rooms/%s/send/m.room.message/%s",
		s.homeserverURL,
		url.PathEscape(s.roomID),
		url.PathEscape(txnID),
	)

	payload := matrixMessagePayload{
		MsgType:       "m.notice",
		Body:          formatMatrixPlain(msg),
		Format:        "org.matrix.custom.html",
		FormattedBody: formatMatrixHTML(msg),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("notify: marshal matrix payload for %s: %w", s.name, err)
	}

	headers := map[string]string{
		"Authorization": "Bearer " + s.accessToken,
	}
	return doBoundedJSONRequest(
		ctx,
		s.httpClient,
		http.MethodPut,
		endpoint,
		body,
		headers,
		s.name,
		s.accessToken,
	)
}

type matrixReactionPayload struct {
	RelatesTo matrixRelatesTo `json:"m.relates_to"`
}

type matrixRelatesTo struct {
	RelType string `json:"rel_type"`
	EventID string `json:"event_id"`
	Key     string `json:"key"`
}

// AddReaction sends a Matrix m.reaction annotation for eventID in roomID (or the
// sink's default roomID when roomID is empty).
func (s *MatrixSink) AddReaction(ctx context.Context, roomID, eventID, emoji, txnID string) error {
	targetRoom := strings.TrimSpace(roomID)
	if targetRoom == "" {
		targetRoom = s.roomID
	}
	if targetRoom == "" {
		return fmt.Errorf("notify: matrix reaction roomId is required")
	}
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return fmt.Errorf("notify: matrix reaction eventId is required")
	}
	key := strings.TrimSpace(emoji)
	if key == "" {
		return fmt.Errorf("notify: matrix reaction key is required")
	}
	tx := strings.TrimSpace(txnID)
	if tx == "" {
		sum := sha256.Sum256([]byte(targetRoom + "|" + evID + "|" + key))
		tx = "faber-rx-" + hex.EncodeToString(sum[:16])
	}

	endpoint := fmt.Sprintf(
		"%s/_matrix/client/v3/rooms/%s/send/m.reaction/%s",
		s.homeserverURL,
		url.PathEscape(targetRoom),
		url.PathEscape(tx),
	)
	payload := matrixReactionPayload{
		RelatesTo: matrixRelatesTo{
			RelType: "m.annotation",
			EventID: evID,
			Key:     key,
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("notify: marshal matrix reaction for %s: %w", s.name, err)
	}
	headers := map[string]string{
		"Authorization": "Bearer " + s.accessToken,
	}
	return doBoundedJSONRequest(
		ctx,
		s.httpClient,
		http.MethodPut,
		endpoint,
		body,
		headers,
		s.name,
		s.accessToken,
	)
}

func formatMatrixPlain(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[faber] %s", notificationHeadline(msg))
	writeApprovalCommands(&b, msg, "")
	if msg.Summary != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(msg.Summary))
	}
	if msg.RunName != "" {
		fmt.Fprintf(&b, "\nRun: %s", msg.RunName)
	}
	for _, k := range sortedDetailKeys(msg.Details) {
		val := formatDetailValue(msg.Details[k])
		if val == "" {
			continue
		}
		fmt.Fprintf(&b, "\n%s: %s", chatDetailLabel(k), val)
	}
	if msg.RunURL != "" {
		fmt.Fprintf(&b, "\nView run: %s", msg.RunURL)
	}
	return b.String()
}

func formatMatrixHTML(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<p><strong>[faber] %s</strong>", html.EscapeString(notificationHeadline(msg)))
	if msg.Summary != "" {
		fmt.Fprintf(&b, "<br/>%s", html.EscapeString(strings.TrimSpace(msg.Summary)))
	}
	b.WriteString("</p>")

	var items []string
	for _, cmd := range approvalCommands(msg) {
		items = append(items, fmt.Sprintf("<li><code>%s</code></li>", html.EscapeString(cmd)))
	}
	if msg.RunName != "" {
		items = append(items, fmt.Sprintf("<li><strong>Run:</strong> <code>%s</code></li>", html.EscapeString(msg.RunName)))
	}
	for _, k := range sortedDetailKeys(msg.Details) {
		val := formatDetailValue(msg.Details[k])
		if val == "" {
			continue
		}
		items = append(items, fmt.Sprintf("<li><strong>%s:</strong> %s</li>", html.EscapeString(chatDetailLabel(k)), html.EscapeString(val)))
	}
	if len(items) > 0 {
		b.WriteString("<ul>")
		for _, item := range items {
			b.WriteString(item)
		}
		b.WriteString("</ul>")
	}

	if msg.RunURL != "" {
		escapedURL := html.EscapeString(msg.RunURL)
		fmt.Fprintf(&b, `<p><a href="%s">Inspect run in Faber</a></p>`, escapedURL)
	}
	return b.String()
}
