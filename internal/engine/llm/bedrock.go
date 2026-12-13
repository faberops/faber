package llm

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	bedrockSigningService     = "bedrock"
	containerCredsExpirySkew  = 2 * time.Minute
	awsSigV4Algorithm         = "AWS4-HMAC-SHA256"
	awsSigV4Terminator        = "aws4_request"
	bedrockCachePointTypeDef  = "default"
	defaultBedrockRegionQuery = "bedrock-runtime"
)

type awsCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// BedrockClient calls the native Amazon Bedrock Converse API using either AWS
// SigV4 signing (IAM access keys or EKS Pod Identity container credentials) or
// a Bedrock API bearer key.
type BedrockClient struct {
	baseURL         string
	region          string
	apiKey          string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	httpClient      *http.Client
	pricing         *PriceTable
	now             func() time.Time

	credMu            sync.Mutex
	cachedCreds       *awsCredentials
	cachedCredsExpiry time.Time
}

var _ Client = (*BedrockClient)(nil)

// NewBedrockClient creates a native Amazon Bedrock Converse API client.
func NewBedrockClient(cfg ClientConfig) *BedrockClient {
	region := resolveBedrockRegion(cfg.AWSRegion, cfg.BaseURL)
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" && region != "" {
		base = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	pt := cfg.Pricing
	if pt == nil {
		pt = DefaultPriceTable()
	}

	return &BedrockClient{
		baseURL:         base,
		region:          region,
		apiKey:          strings.TrimSpace(cfg.APIKey),
		accessKeyID:     strings.TrimSpace(cfg.AWSAccessKeyID),
		secretAccessKey: strings.TrimSpace(cfg.AWSSecretAccessKey),
		sessionToken:    strings.TrimSpace(cfg.AWSSessionToken),
		httpClient:      hc,
		pricing:         pt,
		now:             time.Now,
	}
}

func resolveBedrockRegion(explicit, baseURL string) string {
	if r := strings.TrimSpace(explicit); r != "" {
		return r
	}
	if r := extractRegionFromBedrockURL(baseURL); r != "" {
		return r
	}
	for _, envKey := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "FABER_AWS_REGION"} {
		if r := strings.TrimSpace(os.Getenv(envKey)); r != "" {
			return r
		}
	}
	return ""
}

func extractRegionFromBedrockURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	parts := strings.Split(host, ".")
	for i, part := range parts {
		if (part == defaultBedrockRegionQuery || part == "bedrock-runtime-fips") && i+1 < len(parts) {
			candidate := parts[i+1]
			if candidate != "" && candidate != "amazonaws" && candidate != "vpce" {
				return candidate
			}
		}
	}
	return ""
}

type bedrockCachePoint struct {
	Type string `json:"type"`
}

type bedrockSystemBlock struct {
	Text       string             `json:"text,omitempty"`
	CachePoint *bedrockCachePoint `json:"cachePoint,omitempty"`
}

type bedrockToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type bedrockToolResultContent struct {
	Text string `json:"text,omitempty"`
}

type bedrockToolResult struct {
	ToolUseID string                     `json:"toolUseId"`
	Content   []bedrockToolResultContent `json:"content"`
}

type bedrockReasoningText struct {
	Text string `json:"text,omitempty"`
}

type bedrockReasoningContent struct {
	ReasoningText *bedrockReasoningText `json:"reasoningText,omitempty"`
}

type bedrockContentBlock struct {
	Text             string                   `json:"text,omitempty"`
	ToolUse          *bedrockToolUse          `json:"toolUse,omitempty"`
	ToolResult       *bedrockToolResult       `json:"toolResult,omitempty"`
	ReasoningContent *bedrockReasoningContent `json:"reasoningContent,omitempty"`
}

type bedrockMessage struct {
	Role    string                `json:"role"`
	Content []bedrockContentBlock `json:"content"`
}

type bedrockInferenceConfig struct {
	MaxTokens   int      `json:"maxTokens,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
}

type bedrockToolInputSchema struct {
	JSON json.RawMessage `json:"json"`
}

type bedrockToolSpec struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema bedrockToolInputSchema `json:"inputSchema"`
}

type bedrockTool struct {
	ToolSpec *bedrockToolSpec `json:"toolSpec,omitempty"`
}

type bedrockEmptyObj struct{}

type bedrockToolChoiceTool struct {
	Name string `json:"name"`
}

type bedrockToolChoice struct {
	Auto *bedrockEmptyObj       `json:"auto,omitempty"`
	Any  *bedrockEmptyObj       `json:"any,omitempty"`
	Tool *bedrockToolChoiceTool `json:"tool,omitempty"`
}

type bedrockToolConfig struct {
	Tools      []bedrockTool      `json:"tools"`
	ToolChoice *bedrockToolChoice `json:"toolChoice,omitempty"`
}

type bedrockConverseRequest struct {
	System          []bedrockSystemBlock    `json:"system,omitempty"`
	Messages        []bedrockMessage        `json:"messages"`
	InferenceConfig *bedrockInferenceConfig `json:"inferenceConfig,omitempty"`
	ToolConfig      *bedrockToolConfig      `json:"toolConfig,omitempty"`
}

type bedrockConverseResponse struct {
	Output struct {
		Message bedrockMessage `json:"message"`
	} `json:"output"`
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens           int64 `json:"inputTokens"`
		OutputTokens          int64 `json:"outputTokens"`
		CacheReadInputTokens  int64 `json:"cacheReadInputTokens"`
		CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	} `json:"usage"`
}

// Generate executes one Amazon Bedrock Converse API turn.
func (c *BedrockClient) Generate(ctx context.Context, req Request) (resp *Response, err error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, errors.New("llm(bedrock): model is required")
	}

	region := c.region
	if region == "" {
		region = resolveBedrockRegion("", c.baseURL)
	}
	baseURL := c.baseURL
	if baseURL == "" && region != "" {
		baseURL = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	if baseURL == "" {
		return nil, errors.New("llm(bedrock): base URL or AWS region is required")
	}

	var systemBlocks []bedrockSystemBlock
	if trimmed := strings.TrimSpace(req.RepoStandards); trimmed != "" {
		systemBlocks = append(systemBlocks, bedrockSystemBlock{Text: trimmed})
	}
	if trimmed := strings.TrimSpace(req.SystemPrompt); trimmed != "" {
		systemBlocks = append(systemBlocks, bedrockSystemBlock{Text: trimmed})
	}
	if len(systemBlocks) > 0 && bedrockSupportsPromptCaching(model) {
		systemBlocks = append(systemBlocks, bedrockSystemBlock{
			CachePoint: &bedrockCachePoint{Type: bedrockCachePointTypeDef},
		})
	}

	sortedTools := SortTools(req.Tools)
	syntheticStructuredTool := ""
	if req.ResponseFormat != nil && len(req.ResponseFormat.Schema) > 0 && len(sortedTools) == 0 {
		name := sanitizeBedrockToolName(req.ResponseFormat.Name)
		syntheticStructuredTool = name
		sortedTools = []ToolDefinition{{
			Name:        name,
			Description: "Return the final structured JSON response matching the schema.",
			Parameters:  req.ResponseFormat.Schema,
		}}
	}

	omitTools := syntheticStructuredTool == "" &&
		req.ToolChoice != nil &&
		strings.EqualFold(strings.TrimSpace(req.ToolChoice.Mode), "none")

	var toolConfig *bedrockToolConfig
	if !omitTools && len(sortedTools) > 0 {
		wireTools := make([]bedrockTool, 0, len(sortedTools))
		for _, t := range sortedTools {
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			wireTools = append(wireTools, bedrockTool{
				ToolSpec: &bedrockToolSpec{
					Name:        t.Name,
					Description: t.Description,
					InputSchema: bedrockToolInputSchema{JSON: schema},
				},
			})
		}
		var tc *bedrockToolChoice
		if syntheticStructuredTool != "" {
			if bedrockSupportsNamedToolChoice(model) {
				tc = &bedrockToolChoice{Tool: &bedrockToolChoiceTool{Name: syntheticStructuredTool}}
			} else {
				tc = &bedrockToolChoice{Any: &bedrockEmptyObj{}}
			}
		} else if req.ToolChoice != nil {
			tc = buildBedrockToolChoice(model, req.ToolChoice)
		}
		toolConfig = &bedrockToolConfig{
			Tools:      wireTools,
			ToolChoice: tc,
		}
	}

	wireReq := bedrockConverseRequest{
		System:   systemBlocks,
		Messages: buildBedrockMessages(req.Messages),
		InferenceConfig: &bedrockInferenceConfig{
			MaxTokens:   EffectiveMaxOutputTokens(model, req.MaxOutputTokens, req.ReasoningEffort),
			Temperature: req.Temperature,
		},
		ToolConfig: toolConfig,
	}

	bodyBytes, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("llm(bedrock): marshal request: %w", err)
	}

	endpoint := bedrockConverseEndpoint(baseURL, model)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("llm(bedrock): create http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	creds, bearerToken, err := c.resolveCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearerToken)
	} else {
		if region == "" {
			return nil, errors.New("llm(bedrock): AWS region is required for SigV4 signing")
		}
		nowFn := c.now
		if nowFn == nil {
			nowFn = time.Now
		}
		if err := signAWSV4(httpReq, bodyBytes, creds, region, bedrockSigningService, nowFn()); err != nil {
			return nil, fmt.Errorf("llm(bedrock): sign request: %w", err)
		}
	}

	// #nosec G704 -- endpoint URL comes from trusted Connector/ClientConfig base URL
	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llm(bedrock): do request: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("llm(bedrock): close response body: %w", closeErr))
		}
	}()

	rawBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("llm(bedrock): read response body: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   "bedrock",
			StatusCode: httpResp.StatusCode,
			Message:    truncateErrorMessage(rawBody),
		}
	}

	var parsed bedrockConverseResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return nil, fmt.Errorf("llm(bedrock): decode response: %w", err)
	}

	var (
		textParts      []string
		reasoningParts []string
		toolCalls      []ToolCall
	)
	for _, blk := range parsed.Output.Message.Content {
		if blk.Text != "" {
			textParts = append(textParts, blk.Text)
		}
		if blk.ReasoningContent != nil && blk.ReasoningContent.ReasoningText != nil && blk.ReasoningContent.ReasoningText.Text != "" {
			reasoningParts = append(reasoningParts, blk.ReasoningContent.ReasoningText.Text)
		}
		if blk.ToolUse != nil {
			input := blk.ToolUse.Input
			if len(bytes.TrimSpace(input)) == 0 {
				input = json.RawMessage(`{}`)
			}
			if syntheticStructuredTool != "" && blk.ToolUse.Name == syntheticStructuredTool {
				textParts = append(textParts, string(input))
				continue
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:        blk.ToolUse.ToolUseID,
				Name:      blk.ToolUse.Name,
				Arguments: input,
			})
		}
	}

	totalInput := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheWriteInputTokens
	usage := Usage{
		InputTokens:  totalInput,
		CachedTokens: parsed.Usage.CacheReadInputTokens,
		OutputTokens: parsed.Usage.OutputTokens,
	}
	cost, fromHeader := c.pricing.CalculateCost(model, usage, httpResp.Header.Get(liteLLMCostHeader))
	usage.CostUSD = cost
	usage.CostFromHeader = fromHeader

	return &Response{
		Model:            model,
		Content:          strings.Join(textParts, "\n"),
		ReasoningContent: strings.Join(reasoningParts, "\n"),
		ToolCalls:        toolCalls,
		FinishReason:     parsed.StopReason,
		Usage:            usage,
	}, nil
}

func bedrockConverseEndpoint(baseURL, model string) string {
	return fmt.Sprintf("%s/model/%s/converse", strings.TrimRight(baseURL, "/"), awsURIEncode(model, true))
}

func bedrockSupportsPromptCaching(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lower, "anthropic.") ||
		strings.Contains(lower, "claude") ||
		strings.Contains(lower, "amazon.nova") ||
		strings.HasPrefix(lower, "nova-")
}

// sanitizeBedrockToolName normalizes a synthetic structured-output tool name to
// [a-zA-Z0-9_] because Amazon Nova models fail with HTTP 424 on hyphenated tool names.
func sanitizeBedrockToolName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "structured_output"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "structured_output"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "t_" + out
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// bedrockSupportsNamedToolChoice reports whether model accepts toolConfig.toolChoice.tool.
// Mistral and Meta Llama models on Bedrock reject named toolChoice and accept auto/any instead.
func bedrockSupportsNamedToolChoice(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(lower, "mistral") ||
		strings.Contains(lower, "pixtral") ||
		strings.Contains(lower, "mixtral") ||
		strings.Contains(lower, "meta.llama") ||
		strings.Contains(lower, "llama3") {
		return false
	}
	return true
}

func isBedrockHistoryToolNameChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
}

func sanitizeBedrockHistoryToolName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "invalid_tool"
	}
	valid := true
	for i := 0; i < len(trimmed); i++ {
		if !isBedrockHistoryToolNameChar(trimmed[i]) {
			valid = false
			break
		}
	}
	if valid {
		if len(trimmed) > 64 {
			return trimmed[:64]
		}
		return trimmed
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if isBedrockHistoryToolNameChar(ch) {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "invalid_tool"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func buildBedrockMessages(history []Message) []bedrockMessage {
	out := make([]bedrockMessage, 0, len(history))
	appendTurn := func(role string, blocks []bedrockContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			return
		}
		out = append(out, bedrockMessage{
			Role:    role,
			Content: blocks,
		})
	}

	for _, m := range history {
		switch m.Role {
		case RoleUser:
			if strings.TrimSpace(m.Content) != "" {
				appendTurn("user", []bedrockContentBlock{{Text: m.Content}})
			}
		case RoleAssistant:
			var blocks []bedrockContentBlock
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, bedrockContentBlock{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if len(bytes.TrimSpace(input)) == 0 {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, bedrockContentBlock{
					ToolUse: &bedrockToolUse{
						ToolUseID: tc.ID,
						Name:      sanitizeBedrockHistoryToolName(tc.Name),
						Input:     input,
					},
				})
			}
			appendTurn("assistant", blocks)
		case RoleTool:
			text := m.Content
			if strings.TrimSpace(text) == "" {
				text = "{}"
			}
			appendTurn("user", []bedrockContentBlock{{
				ToolResult: &bedrockToolResult{
					ToolUseID: m.ToolCallID,
					Content:   []bedrockToolResultContent{{Text: text}},
				},
			}})
		}
	}

	if len(out) > 0 && out[0].Role != "user" {
		out = append([]bedrockMessage{{
			Role:    "user",
			Content: []bedrockContentBlock{{Text: "Continue."}},
		}}, out...)
	}
	return out
}

func buildBedrockToolChoice(model string, choice *ToolChoice) *bedrockToolChoice {
	switch strings.ToLower(strings.TrimSpace(choice.Mode)) {
	case "tool":
		if !bedrockSupportsNamedToolChoice(model) {
			return &bedrockToolChoice{Any: &bedrockEmptyObj{}}
		}
		return &bedrockToolChoice{Tool: &bedrockToolChoiceTool{Name: choice.Name}}
	case "required":
		return &bedrockToolChoice{Any: &bedrockEmptyObj{}}
	case "none":
		return nil
	default:
		return &bedrockToolChoice{Auto: &bedrockEmptyObj{}}
	}
}

func (c *BedrockClient) resolveCredentials(ctx context.Context) (awsCredentials, string, error) {
	if c.accessKeyID != "" && c.secretAccessKey != "" {
		return awsCredentials{
			AccessKeyID:     c.accessKeyID,
			SecretAccessKey: c.secretAccessKey,
			SessionToken:    c.sessionToken,
		}, "", nil
	}

	if c.apiKey != "" {
		if strings.HasPrefix(c.apiKey, "{") {
			creds, err := parseBedrockJSONCredentials(c.apiKey)
			if err != nil {
				return awsCredentials{}, "", err
			}
			return creds, "", nil
		}
		if strings.Contains(c.apiKey, ":") {
			parts := strings.SplitN(c.apiKey, ":", 3)
			accessKey := strings.TrimSpace(parts[0])
			secretKey := strings.TrimSpace(parts[1])
			var sessionTok string
			if len(parts) == 3 {
				sessionTok = strings.TrimSpace(parts[2])
			}
			if accessKey == "" || secretKey == "" {
				return awsCredentials{}, "", errors.New("llm(bedrock): apiKey accessKeyId:secretAccessKey format requires non-empty access key and secret key")
			}
			return awsCredentials{
				AccessKeyID:     accessKey,
				SecretAccessKey: secretKey,
				SessionToken:    sessionTok,
			}, "", nil
		}
		return awsCredentials{}, c.apiKey, nil
	}

	if creds, ok, err := c.fetchContainerCredentials(ctx); err != nil {
		return awsCredentials{}, "", err
	} else if ok {
		return creds, "", nil
	}

	if ak := strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")); ak != "" {
		if sk := strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")); sk != "" {
			return awsCredentials{
				AccessKeyID:     ak,
				SecretAccessKey: sk,
				SessionToken:    strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN")),
			}, "", nil
		}
	}

	if ak := strings.TrimSpace(os.Getenv("FABER_AWS_ACCESS_KEY_ID")); ak != "" {
		if sk := strings.TrimSpace(os.Getenv("FABER_AWS_SECRET_ACCESS_KEY")); sk != "" {
			return awsCredentials{
				AccessKeyID:     ak,
				SecretAccessKey: sk,
				SessionToken:    strings.TrimSpace(os.Getenv("FABER_AWS_SESSION_TOKEN")),
			}, "", nil
		}
	}

	return awsCredentials{}, "", errors.New("llm(bedrock): AWS credentials or Bedrock API key are required")
}

func parseBedrockJSONCredentials(raw string) (awsCredentials, error) {
	var parsed struct {
		AccessKeyID        string `json:"accessKeyId"`
		SecretAccessKey    string `json:"secretAccessKey"`
		SessionToken       string `json:"sessionToken"`
		Token              string `json:"token"`
		AWSAccessKeyID     string `json:"AWS_ACCESS_KEY_ID"`
		AWSSecretAccessKey string `json:"AWS_SECRET_ACCESS_KEY"`
		AWSSessionToken    string `json:"AWS_SESSION_TOKEN"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return awsCredentials{}, fmt.Errorf("llm(bedrock): parse JSON credentials: %w", err)
	}
	ak := strings.TrimSpace(parsed.AccessKeyID)
	if ak == "" {
		ak = strings.TrimSpace(parsed.AWSAccessKeyID)
	}
	sk := strings.TrimSpace(parsed.SecretAccessKey)
	if sk == "" {
		sk = strings.TrimSpace(parsed.AWSSecretAccessKey)
	}
	st := strings.TrimSpace(parsed.SessionToken)
	if st == "" {
		st = strings.TrimSpace(parsed.Token)
	}
	if st == "" {
		st = strings.TrimSpace(parsed.AWSSessionToken)
	}
	if ak == "" || sk == "" {
		return awsCredentials{}, errors.New("llm(bedrock): JSON credentials missing accessKeyId or secretAccessKey")
	}
	return awsCredentials{
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		SessionToken:    st,
	}, nil
}

func (c *BedrockClient) fetchContainerCredentials(ctx context.Context) (creds awsCredentials, ok bool, err error) {
	uri := strings.TrimSpace(os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"))
	if uri == "" {
		return awsCredentials{}, false, nil
	}

	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}

	c.credMu.Lock()
	defer c.credMu.Unlock()

	if c.cachedCreds != nil && nowFn().Before(c.cachedCredsExpiry) {
		return *c.cachedCreds, true, nil
	}

	var authToken string
	if tokenFile := strings.TrimSpace(os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE")); tokenFile != "" {
		// #nosec G304,G703 -- token file path is supplied by EKS Pod Identity environment configuration
		data, readErr := os.ReadFile(tokenFile)
		if readErr != nil {
			return awsCredentials{}, false, fmt.Errorf("llm(bedrock): read container auth token file: %w", readErr)
		}
		authToken = strings.TrimSpace(string(data))
	} else {
		authToken = strings.TrimSpace(os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"))
	}

	// #nosec G704 -- URI is supplied by EKS Pod Identity / ECS container credentials environment configuration
	httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if reqErr != nil {
		return awsCredentials{}, false, fmt.Errorf("llm(bedrock): create container credentials request: %w", reqErr)
	}
	if authToken != "" {
		httpReq.Header.Set("Authorization", authToken)
	}

	// #nosec G704 -- URI is supplied by EKS Pod Identity / ECS container credentials environment configuration
	httpResp, doErr := c.httpClient.Do(httpReq)
	if doErr != nil {
		return awsCredentials{}, false, fmt.Errorf("llm(bedrock): fetch container credentials: %w", doErr)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("llm(bedrock): close container credentials body: %w", closeErr))
		}
	}()

	body, readErr := io.ReadAll(httpResp.Body)
	if readErr != nil {
		return awsCredentials{}, false, fmt.Errorf("llm(bedrock): read container credentials body: %w", readErr)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return awsCredentials{}, false, fmt.Errorf("llm(bedrock): container credentials http %d: %s", httpResp.StatusCode, truncateErrorMessage(body))
	}

	var parsed struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		Token           string `json:"Token"`
		SessionToken    string `json:"SessionToken"`
		Expiration      string `json:"Expiration"`
	}
	if unmarshalErr := json.Unmarshal(body, &parsed); unmarshalErr != nil {
		return awsCredentials{}, false, fmt.Errorf("llm(bedrock): decode container credentials: %w", unmarshalErr)
	}

	sessionTok := strings.TrimSpace(parsed.Token)
	if sessionTok == "" {
		sessionTok = strings.TrimSpace(parsed.SessionToken)
	}
	creds = awsCredentials{
		AccessKeyID:     strings.TrimSpace(parsed.AccessKeyID),
		SecretAccessKey: strings.TrimSpace(parsed.SecretAccessKey),
		SessionToken:    sessionTok,
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return awsCredentials{}, false, errors.New("llm(bedrock): container credentials missing AccessKeyId or SecretAccessKey")
	}

	if expStr := strings.TrimSpace(parsed.Expiration); expStr != "" {
		if exp, parseErr := time.Parse(time.RFC3339Nano, expStr); parseErr == nil {
			cached := creds
			c.cachedCreds = &cached
			c.cachedCredsExpiry = exp.Add(-containerCredsExpirySkew)
		}
	}

	return creds, true, nil
}

// signAWSV4 signs an HTTP request using AWS Signature Version 4 for non-S3
// services. Path segments are double-encoded in the canonical URI per AWS
// SigV4 rules so model IDs containing colons or slashes verify accurately.
func signAWSV4(req *http.Request, payload []byte, creds awsCredentials, region, service string, now time.Time) error {
	if req == nil || req.URL == nil {
		return errors.New("request and URL are required")
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return errors.New("AWS access key ID and secret access key are required")
	}
	if region == "" || service == "" {
		return errors.New("AWS region and service are required")
	}

	t := now.UTC()
	amzDate := t.Format("20060102T150405Z")
	dateStamp := t.Format("20060102")
	payloadHash := sha256Hex(payload)

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	headersToSign := map[string]string{
		"host":                 normalizeHeaderValue(host),
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := strings.TrimSpace(req.Header.Get("Content-Type")); ct != "" {
		headersToSign["content-type"] = normalizeHeaderValue(ct)
	}
	if creds.SessionToken != "" {
		headersToSign["x-amz-security-token"] = normalizeHeaderValue(creds.SessionToken)
	}

	headerNames := make([]string, 0, len(headersToSign))
	for k := range headersToSign {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames)

	var canonicalHeaders strings.Builder
	for _, name := range headerNames {
		canonicalHeaders.WriteString(name)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headersToSign[name])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	canonicalURI := awsCanonicalURI(req.URL)
	canonicalQuery := awsCanonicalQueryString(req.URL)

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/%s", dateStamp, region, service, awsSigV4Terminator)
	stringToSign := strings.Join([]string{
		awsSigV4Algorithm,
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, awsSigV4Terminator)
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		awsSigV4Algorithm,
		creds.AccessKeyID,
		credentialScope,
		signedHeaders,
		signature,
	)
	req.Header.Set("Authorization", authHeader)
	return nil
}

// awsCanonicalURI builds the AWS SigV4 canonical URI for non-S3 services by
// RFC 3986 encoding the already-escaped request path (double-encoding reserved
// bytes such as %3A to %253A while preserving path separators).
func awsCanonicalURI(u *url.URL) string {
	escaped := u.EscapedPath()
	if escaped == "" {
		return "/"
	}
	return awsURIEncode(escaped, false)
}

func awsCanonicalQueryString(u *url.URL) string {
	if u.RawQuery == "" {
		return ""
	}
	query := u.Query()
	type kv struct {
		k string
		v string
	}
	var pairs []kv
	for k, vals := range query {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{k: ek, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{k: ek, v: awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string, encodeSlash bool) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' ||
			(!encodeSlash && c == '/') {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

func normalizeHeaderValue(v string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	writeHash(mac, []byte(data))
	return mac.Sum(nil)
}
