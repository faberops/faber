package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxAPIResponseBytes = 16 << 20 // 16 MiB
	maxErrorBodyBytes   = 64 << 10 // 64 KiB
	maxSSELineBytes     = 4 << 20  // 4 MiB
)

// ClientConfig configures the faber HTTP API client.
type ClientConfig struct {
	ServerURL  string
	Token      string
	Timeout    time.Duration
	Version    string
	HTTPClient *http.Client
}

// Client talks to faber's HTTP JSON and SSE API.
type Client struct {
	baseURL    string
	token      string
	userAgent  string
	timeout    time.Duration
	httpClient *http.Client
}

// NewClient constructs a validated faber HTTP API client.
func NewClient(cfg ClientConfig) (*Client, error) {
	rawURL := strings.TrimSpace(cfg.ServerURL)
	if rawURL == "" {
		rawURL = DefaultServerURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("invalid server URL scheme %q (want http or https)", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, errors.New("invalid server URL: missing host")
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	timeout := cfg.Timeout
	if timeout < 0 {
		return nil, errors.New("timeout must be non-negative")
	}
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}

	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = "dev"
	}

	return &Client{
		baseURL:    strings.TrimRight(parsed.String(), "/"),
		token:      strings.TrimSpace(cfg.Token),
		userAgent:  "faberctl/" + ver,
		timeout:    timeout,
		httpClient: hc,
	}, nil
}

// BaseURL returns the normalized server base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Health calls GET /api/v1/health. It returns the decoded response even on HTTP 503
// so callers can inspect degraded status details alongside the APIError.
func (c *Client) Health(ctx context.Context) (resp *HealthResponse, err error) {
	raw, status, reqErr := c.doRaw(ctx, http.MethodGet, "/api/v1/health", nil, nil)
	if reqErr != nil {
		return nil, reqErr
	}
	var out HealthResponse
	if len(bytes.TrimSpace(raw)) > 0 {
		if decErr := json.Unmarshal(raw, &out); decErr != nil && status >= 200 && status < 300 {
			return nil, fmt.Errorf("decode health response: %w", decErr)
		}
	}
	if status < 200 || status >= 300 {
		return &out, c.parseError(status, raw)
	}
	return &out, nil
}

// Overview calls GET /api/v1/overview and returns both the decoded stats and raw JSON.
func (c *Client) Overview(ctx context.Context) (*OverviewStats, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/overview", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var stats OverviewStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		return nil, nil, fmt.Errorf("decode overview response: %w", err)
	}
	return &stats, json.RawMessage(raw), nil
}

// ListRuns calls GET /api/v1/runs with optional filter query parameters.
func (c *Client) ListRuns(ctx context.Context, filter RunListFilter) (*ListRunsResponse, json.RawMessage, error) {
	q := url.Values{}
	if v := strings.TrimSpace(filter.Policy); v != "" {
		q.Set("policy", v)
	}
	if v := strings.TrimSpace(filter.Phase); v != "" {
		q.Set("phase", v)
	}
	if filter.Tier != nil {
		q.Set("tier", strconv.Itoa(*filter.Tier))
	}
	if v := strings.TrimSpace(filter.PRState); v != "" {
		q.Set("prState", v)
	}
	if v := strings.TrimSpace(filter.Since); v != "" {
		q.Set("since", v)
	}
	if filter.Limit > 0 {
		q.Set("limit", strconv.Itoa(filter.Limit))
	}

	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/runs", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out ListRunsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode runs list response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// GetRun calls GET /api/v1/runs/{id}.
func (c *Client) GetRun(ctx context.Context, id string) (*RunDetailResponse, json.RawMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil, errors.New("run id is required")
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/runs/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out RunDetailResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode run detail response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// GetArtifact calls GET /api/v1/artifacts/{id} and returns the raw artifact body and content type.
func (c *Client) GetArtifact(ctx context.Context, id string) (body []byte, contentType string, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, "", errors.New("artifact id is required")
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/artifacts/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return nil, "", err
	}
	// #nosec G704 -- server URL is explicitly configured by the CLI operator via --server or FABER_SERVER
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", c.transportError(err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if readErr != nil {
		return nil, "", fmt.Errorf("read artifact response: %w", c.sanitizeError(readErr))
	}
	if len(data) > maxAPIResponseBytes {
		return nil, "", errors.New("artifact response exceeds 16 MiB limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", c.parseError(resp.StatusCode, data)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// GetRunDiff fetches the latest git_diff artifact for runID.
func (c *Client) GetRunDiff(ctx context.Context, runID string) (*RunDiffResult, error) {
	detail, _, err := c.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}

	var diffMeta *ArtifactMeta
	for i := range detail.Artifacts {
		art := &detail.Artifacts[i]
		if art.Kind != "git_diff" {
			continue
		}
		if diffMeta == nil || art.CreatedAt.After(diffMeta.CreatedAt) || art.CreatedAt.Equal(diffMeta.CreatedAt) {
			diffMeta = art
		}
	}
	if diffMeta == nil {
		return nil, fmt.Errorf("no git_diff artifact found for run %s", strings.TrimSpace(runID))
	}

	body, ct, err := c.GetArtifact(ctx, diffMeta.ID)
	if err != nil {
		return nil, err
	}
	if ct == "" {
		ct = diffMeta.ContentType
	}
	return &RunDiffResult{
		RunID:       detail.Run.ID,
		ArtifactID:  diffMeta.ID,
		Kind:        diffMeta.Kind,
		ContentType: ct,
		SizeBytes:   int64(len(body)),
		Diff:        string(body),
	}, nil
}

// TriggerRun calls POST /api/v1/policies/{name}/runs to trigger an asynchronous run.
func (c *Client) TriggerRun(ctx context.Context, policy string, payload TriggerRunRequest) (*TriggerRunResponse, json.RawMessage, error) {
	policy = strings.TrimSpace(policy)
	if policy == "" {
		return nil, nil, errors.New("policy name is required")
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/policies/"+url.PathEscape(policy)+"/runs", nil, payload)
	if err != nil {
		return nil, nil, err
	}
	var out TriggerRunResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode trigger run response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// InvokePolicy calls POST /v1/invoke/{policy} to trigger and wait for a synchronous run.
func (c *Client) InvokePolicy(ctx context.Context, policy string, payload InvokeRequest) (*InvokeResponse, json.RawMessage, error) {
	policy = strings.TrimSpace(policy)
	if policy == "" {
		return nil, nil, errors.New("policy name is required")
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/v1/invoke/"+url.PathEscape(policy), nil, payload)
	if err != nil {
		return nil, nil, err
	}
	var out InvokeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode invoke response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// CancelRun calls POST /api/v1/runs/{id}/cancel.
func (c *Client) CancelRun(ctx context.Context, id string) (*CancelRunResponse, json.RawMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil, errors.New("run id is required")
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/runs/"+url.PathEscape(id)+"/cancel", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out CancelRunResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode cancel response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// RetryRun calls POST /api/v1/runs/{id}/retry.
func (c *Client) RetryRun(ctx context.Context, id string) (*TriggerRunResponse, json.RawMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil, errors.New("run id is required")
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/runs/"+url.PathEscape(id)+"/retry", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out TriggerRunResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode retry response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ApproveRun calls POST /api/v1/runs/{id}/approve.
func (c *Client) ApproveRun(ctx context.Context, id string, req ApprovalDecisionRequest) (*ApprovalDecisionResponse, json.RawMessage, error) {
	return c.decideRun(ctx, id, "approve", req)
}

// RejectRun calls POST /api/v1/runs/{id}/reject.
func (c *Client) RejectRun(ctx context.Context, id string, req ApprovalDecisionRequest) (*ApprovalDecisionResponse, json.RawMessage, error) {
	return c.decideRun(ctx, id, "reject", req)
}

func (c *Client) decideRun(ctx context.Context, id, verb string, req ApprovalDecisionRequest) (*ApprovalDecisionResponse, json.RawMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil, errors.New("run id is required")
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/runs/"+url.PathEscape(id)+"/"+verb, nil, req)
	if err != nil {
		return nil, nil, err
	}
	var out ApprovalDecisionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode %s response: %w", verb, err)
	}
	return &out, json.RawMessage(raw), nil
}

// ListPolicies calls GET /api/v1/policies.
func (c *Client) ListPolicies(ctx context.Context, namespace string) (*ListPoliciesResponse, json.RawMessage, error) {
	q := url.Values{}
	if ns := strings.TrimSpace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/policies", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out ListPoliciesResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode policies list response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ListRepositories calls GET /api/v1/repositories.
func (c *Client) ListRepositories(ctx context.Context, namespace string) (*ListRepositoriesResponse, json.RawMessage, error) {
	q := url.Values{}
	if ns := strings.TrimSpace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/repositories", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out ListRepositoriesResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode repositories list response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ExportAudit calls GET /api/v1/audit and returns the decoded JSON envelope and raw JSON.
func (c *Client) ExportAudit(ctx context.Context, filter AuditFilter) (*AuditListResponse, json.RawMessage, error) {
	q := buildAuditQuery(filter, "")
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/audit", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out AuditListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode audit response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ExportAuditJSONL calls GET /api/v1/audit?format=jsonl with Accept: application/x-ndjson
// and returns the raw newline-delimited JSON stream.
func (c *Client) ExportAuditJSONL(ctx context.Context, filter AuditFilter) (data []byte, err error) {
	q := buildAuditQuery(filter, "jsonl")
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/audit", q, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/x-ndjson")

	// #nosec G704 -- server URL is explicitly configured by the CLI operator via --server or FABER_SERVER
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.transportError(err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, readErr := readBodyLimited(resp.Body, maxAPIResponseBytes)
	if readErr != nil {
		return nil, fmt.Errorf("read audit stream: %w", c.sanitizeError(readErr))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseError(resp.StatusCode, body)
	}
	return body, nil
}

func buildAuditQuery(filter AuditFilter, format string) url.Values {
	q := url.Values{}
	if v := strings.TrimSpace(filter.Policy); v != "" {
		q.Set("policy", v)
	}
	if v := strings.TrimSpace(filter.Namespace); v != "" {
		q.Set("namespace", v)
	}
	if v := strings.TrimSpace(filter.EventType); v != "" {
		q.Set("eventType", v)
	}
	if v := strings.TrimSpace(filter.Since); v != "" {
		q.Set("since", v)
	}
	if filter.Limit > 0 {
		q.Set("limit", strconv.Itoa(filter.Limit))
	}
	if format != "" {
		q.Set("format", format)
	}
	return q
}

// WatchRun streams SSE events from GET /api/v1/events?runId=<id>, invoking onEvent for
// each decoded RunEvent until a terminal phase or WaitingApproval event arrives, the
// stream closes, or ctx is cancelled.
func (c *Client) WatchRun(ctx context.Context, runID string, afterID int64, onEvent func(RunEvent) error) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return errors.New("run id is required")
	}
	q := url.Values{}
	q.Set("runId", runID)
	if afterID > 0 {
		q.Set("afterId", strconv.FormatInt(afterID, 10))
	}
	return c.StreamEvents(ctx, q, func(ev RunEvent) (bool, error) {
		if ev.RunID == "" {
			ev.RunID = runID
		}
		if onEvent != nil {
			if err := onEvent(ev); err != nil {
				return false, err
			}
		}
		return isWatchStopEvent(ev), nil
	})
}

// EventStreamQuery restricts GET /api/v1/events for StreamEvents callers.
type EventStreamQuery struct {
	RunID      string
	Automation string
	Namespace  string
	AfterID    int64
}

// Values encodes the query for the SSE endpoint.
func (q EventStreamQuery) Values() url.Values {
	v := url.Values{}
	if s := strings.TrimSpace(q.RunID); s != "" {
		v.Set("runId", s)
	}
	if s := strings.TrimSpace(q.Automation); s != "" {
		v.Set("policy", s)
	}
	if s := strings.TrimSpace(q.Namespace); s != "" {
		v.Set("namespace", s)
	}
	if q.AfterID > 0 {
		v.Set("afterId", strconv.FormatInt(q.AfterID, 10))
	}
	return v
}

// StreamEvents streams SSE events from GET /api/v1/events with query q and calls
// onEvent for each decoded RunEvent until onEvent returns stop, the stream
// closes, or ctx is cancelled.
func (c *Client) StreamEvents(ctx context.Context, q url.Values, onEvent func(RunEvent) (bool, error)) (err error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/events", q, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	// Copy the client without a fixed whole-request timeout so SSE streams are bounded by ctx.
	streamClient := *c.httpClient
	streamClient.Timeout = 0

	// #nosec G704 -- server URL is explicitly configured by the CLI operator via --server or FABER_SERVER
	resp, err := streamClient.Do(req)
	if err != nil {
		return c.transportError(err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, readErr := readBodyLimited(resp.Body, maxErrorBodyBytes)
		if readErr != nil {
			return &APIError{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		}
		return c.parseError(resp.StatusCode, errBody)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSELineBytes)

	var (
		eventID   string
		eventType string
		dataLines []string
	)

	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			eventID = ""
			eventType = ""
			return false, nil
		}
		rawData := strings.Join(dataLines, "\n")
		curID := eventID
		curType := eventType
		eventID = ""
		eventType = ""
		dataLines = dataLines[:0]

		var ev RunEvent
		if err := json.Unmarshal([]byte(rawData), &ev); err != nil {
			return false, fmt.Errorf("decode SSE event payload: %w", err)
		}
		if ev.Type == "" && curType != "" {
			ev.Type = curType
		}
		if ev.ID == 0 && curID != "" {
			if parsedID, parseErr := strconv.ParseInt(curID, 10, 64); parseErr == nil {
				ev.ID = parsedID
			}
		}
		if onEvent == nil {
			return false, nil
		}
		return onEvent(ev)
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			stop, err := dispatch()
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			// SSE keepalive comment.
			continue
		}
		field, value, hasColon := strings.Cut(line, ":")
		if !hasColon {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			eventID = value
		case "event":
			eventType = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("read SSE stream: %w", c.sanitizeError(scanErr))
	}

	if len(dataLines) > 0 {
		if _, err := dispatch(); err != nil {
			return err
		}
	}
	return nil
}

func isWatchStopEvent(ev RunEvent) bool {
	switch ev.Type {
	case "run.waiting_approval",
		"run.failed",
		"run.skipped",
		"run.cancelled",
		"run.rejected",
		"run.approval_expired",
		"run.succeeded":
		return true
	}

	if strings.TrimSpace(ev.PayloadJSON) != "" {
		var payload struct {
			Phase string `json:"phase"`
		}
		if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err == nil {
			if isWatchStopPhase(payload.Phase) {
				return true
			}
		}
	}
	return false
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody any) ([]byte, error) {
	raw, status, err := c.doRaw(ctx, method, path, query, reqBody)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.parseError(status, raw)
	}
	return raw, nil
}

func (c *Client) doRaw(ctx context.Context, method, path string, query url.Values, reqBody any) (body []byte, statusCode int, err error) {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, marshalErr := json.Marshal(reqBody)
		if marshalErr != nil {
			return nil, 0, fmt.Errorf("encode request body: %w", marshalErr)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := c.newRequest(ctx, method, path, query, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- server URL is explicitly configured by the CLI operator via --server or FABER_SERVER
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, c.transportError(err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	data, readErr := readBodyLimited(resp.Body, maxAPIResponseBytes)
	if readErr != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", c.sanitizeError(readErr))
	}
	return data, resp.StatusCode, nil
}

// GetSystemPause calls GET /api/v1/system/pause.
func (c *Client) GetSystemPause(ctx context.Context) (*SystemPauseState, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/system/pause", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out SystemPauseState
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode system pause response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// SetSystemPause calls POST /api/v1/system/pause to pause or resume all runs.
func (c *Client) SetSystemPause(ctx context.Context, req SystemPauseRequest) (*SystemPauseState, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/system/pause", nil, req)
	if err != nil {
		return nil, nil, err
	}
	var out SystemPauseState
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode system pause response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ResetCircuit calls POST /api/v1/policies/{name}/circuit/reset to clear an open circuit breaker.
func (c *Client) ResetCircuit(ctx context.Context, automation, namespace string) (*ResetCircuitResponse, json.RawMessage, error) {
	name := strings.TrimSpace(automation)
	if name == "" {
		return nil, nil, errors.New("automation name is required")
	}
	q := url.Values{}
	if ns := strings.TrimSpace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	path := "/api/v1/policies/" + url.PathEscape(name) + "/circuit/reset"
	raw, err := c.doJSON(ctx, http.MethodPost, path, q, struct{}{})
	if err != nil {
		return nil, nil, err
	}
	var out ResetCircuitResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode circuit reset response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// PromoteTrust calls POST /api/v1/automations/{name}/trust/promote to promote earned trust within ceilings.
func (c *Client) PromoteTrust(ctx context.Context, automation string, req PromoteTrustRequest) (*PromoteTrustResponse, json.RawMessage, error) {
	name := strings.TrimSpace(automation)
	if name == "" {
		return nil, nil, errors.New("automation name is required")
	}
	q := url.Values{}
	if ns := strings.TrimSpace(req.Namespace); ns != "" {
		q.Set("namespace", ns)
	}
	path := "/api/v1/automations/" + url.PathEscape(name) + "/trust/promote"
	raw, err := c.doJSON(ctx, http.MethodPost, path, q, req)
	if err != nil {
		return nil, nil, err
	}
	var out PromoteTrustResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode trust promote response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// GetScorecard calls GET /api/v1/scorecard with an optional day window and namespace filter.
func (c *Client) GetScorecard(ctx context.Context, days int, namespace string) (*ShadowScorecard, json.RawMessage, error) {
	q := url.Values{}
	if days > 0 {
		q.Set("days", strconv.Itoa(days))
	}
	if ns := strings.TrimSpace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/scorecard", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out ShadowScorecard
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode scorecard response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// GetScorecardMarkdown calls GET /api/v1/scorecard?format=markdown to fetch the
// exportable executive Markdown report.
func (c *Client) GetScorecardMarkdown(ctx context.Context, days int, namespace string) (string, error) {
	q := url.Values{}
	if days > 0 {
		q.Set("days", strconv.Itoa(days))
	}
	if ns := strings.TrimSpace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	q.Set("format", "markdown")
	raw, status, err := c.doRaw(ctx, http.MethodGet, "/api/v1/scorecard", q, nil)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", c.parseError(status, raw)
	}
	return string(raw), nil
}

// ListMemory calls GET /api/v1/memory with optional namespace, tier, automation, query and limit filters.
func (c *Client) ListMemory(ctx context.Context, opts MemoryQueryOptions) (*MemoryListResponse, json.RawMessage, error) {
	q := url.Values{}
	if ns := strings.TrimSpace(opts.Namespace); ns != "" {
		q.Set("namespace", ns)
	}
	if query := strings.TrimSpace(opts.Query); query != "" {
		q.Set("q", query)
	}
	if tier := strings.TrimSpace(opts.Tier); tier != "" {
		q.Set("tier", tier)
	}
	if auto := strings.TrimSpace(opts.Automation); auto != "" {
		q.Set("automation", auto)
	}
	if opts.IncludeBronze != nil {
		q.Set("includeBronze", strconv.FormatBool(*opts.IncludeBronze))
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/memory", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out MemoryListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode memory response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ForgetMemory calls DELETE /api/v1/memory/{id} to perform a cascading delete.
func (c *Client) ForgetMemory(ctx context.Context, id string) (*MemoryDeleteResponse, json.RawMessage, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return nil, nil, errors.New("memory entry id is required")
	}
	path := "/api/v1/memory/" + url.PathEscape(trimmed)
	raw, err := c.doJSON(ctx, http.MethodDelete, path, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out MemoryDeleteResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode memory forget response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// ListClusters fetches GET /api/v1/clusters.
func (c *Client) ListClusters(ctx context.Context, namespace string) ([]ClusterView, json.RawMessage, error) {
	q := url.Values{}
	if strings.TrimSpace(namespace) != "" {
		q.Set("namespace", strings.TrimSpace(namespace))
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/clusters", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out []ClusterView
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode clusters response: %w", err)
	}
	return out, json.RawMessage(raw), nil
}

// ListFleetClusters fetches GET /api/v1/fleet/clusters.
func (c *Client) ListFleetClusters(ctx context.Context) ([]FleetCluster, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/fleet/clusters", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out []FleetCluster
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode fleet clusters response: %w", err)
	}
	return out, json.RawMessage(raw), nil
}

// ListFleetRuns fetches GET /api/v1/fleet/runs.
func (c *Client) ListFleetRuns(ctx context.Context, filter FleetRunsFilter) ([]FleetRunSummary, json.RawMessage, error) {
	q := url.Values{}
	if strings.TrimSpace(filter.Cluster) != "" {
		q.Set("cluster", strings.TrimSpace(filter.Cluster))
	}
	if strings.TrimSpace(filter.Status) != "" {
		q.Set("status", strings.TrimSpace(filter.Status))
	}
	if strings.TrimSpace(filter.Policy) != "" {
		q.Set("policy", strings.TrimSpace(filter.Policy))
	}
	if strings.TrimSpace(filter.Namespace) != "" {
		q.Set("namespace", strings.TrimSpace(filter.Namespace))
	}
	if filter.Limit > 0 {
		q.Set("limit", strconv.Itoa(filter.Limit))
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/fleet/runs", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out []FleetRunSummary
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode fleet runs response: %w", err)
	}
	return out, json.RawMessage(raw), nil
}

// DecideFleetRun queues an approve or reject command on a Hub for a spoke run.
func (c *Client) DecideFleetRun(ctx context.Context, clusterID, runID string, approve bool, reason string) (*FleetCommand, json.RawMessage, error) {
	cid := strings.TrimSpace(clusterID)
	rid := strings.TrimSpace(runID)
	if cid == "" || rid == "" {
		return nil, nil, errors.New("cluster id and run id are required")
	}
	action := "reject"
	if approve {
		action = "approve"
	}
	path := fmt.Sprintf("/api/v1/fleet/clusters/%s/runs/%s/%s", url.PathEscape(cid), url.PathEscape(rid), action)
	req := FleetDecisionRequest{
		Reason:  strings.TrimSpace(reason),
		Comment: strings.TrimSpace(reason),
	}
	raw, err := c.doJSON(ctx, http.MethodPost, path, nil, req)
	if err != nil {
		return nil, nil, err
	}
	var out FleetCommand
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode fleet %s response: %w", action, err)
	}
	return &out, json.RawMessage(raw), nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Request, error) {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, c.sanitizeError(err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("X-Faber-Origin", "cli")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *Client) transportError(err error) error {
	return fmt.Errorf("%w (%s)", c.sanitizeError(err), apiUnreachableHint)
}

func (c *Client) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	if c.token == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, c.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, c.token, "[REDACTED]"))
}

func readBodyLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d byte limit", limit)
	}
	return data, nil
}

func (c *Client) parseError(status int, body []byte) error {
	apiErr := parseAPIError(status, body)
	if c.token != "" && strings.Contains(apiErr.Message, c.token) {
		apiErr.Message = strings.ReplaceAll(apiErr.Message, c.token, "[REDACTED]")
	}
	return apiErr
}

func parseAPIError(status int, body []byte) *APIError {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var envelope struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err == nil && strings.TrimSpace(envelope.Error) != "" {
			return &APIError{
				StatusCode: status,
				Message:    strings.TrimSpace(envelope.Error),
			}
		}
		msg := string(trimmed)
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return &APIError{
			StatusCode: status,
			Message:    msg,
		}
	}
	return &APIError{
		StatusCode: status,
		Message:    http.StatusText(status),
	}
}
