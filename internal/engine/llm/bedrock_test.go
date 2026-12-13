package llm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustSlice(t *testing.T, v any) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T", v)
	}
	return s
}

func computeReferenceSigV4(
	method, canonicalURI, canonicalQuery, host, contentType, amzDate, dateStamp, region, service, secretKey, sessionToken string,
	payload []byte,
) (signedHeaders, signature string) {
	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	var headerLines []string
	var names []string
	add := func(k, v string) {
		names = append(names, k)
		headerLines = append(headerLines, k+":"+v+"\n")
	}
	if contentType != "" {
		add("content-type", contentType)
	}
	add("host", host)
	add("x-amz-content-sha256", payloadHash)
	add("x-amz-date", amzDate)
	if sessionToken != "" {
		add("x-amz-security-token", sessionToken)
	}

	signedHeaders = strings.Join(names, ";")
	canonicalReq := method + "\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		strings.Join(headerLines, "") + "\n" +
		signedHeaders + "\n" +
		payloadHash

	reqSum := sha256.Sum256([]byte(canonicalReq))
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(reqSum[:])

	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(msg))
		return h.Sum(nil)
	}
	kDate := mac([]byte("AWS4"+secretKey), dateStamp)
	kRegion := mac(kDate, region)
	kService := mac(kRegion, service)
	kSigning := mac(kService, "aws4_request")
	return signedHeaders, hex.EncodeToString(mac(kSigning, stringToSign))
}

func TestBedrockSigV4DoubleEncodesColonAndDotModelIDs(t *testing.T) {
	fixedTime := time.Date(2026, 12, 4, 10, 15, 30, 0, time.UTC)
	cases := []struct {
		name             string
		model            string
		sessionToken     string
		wantEscapedPath  string
		wantCanonicalURI string
	}{
		{
			name:             "inference profile with dot and colon",
			model:            "eu.anthropic.claude-3-5-sonnet-20241022-v2:0",
			sessionToken:     "",
			wantEscapedPath:  "/model/eu.anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse",
			wantCanonicalURI: "/model/eu.anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse",
		},
		{
			name:             "inference profile with session token",
			model:            "us.amazon.nova-pro-v1:0",
			sessionToken:     "IQoJb3JpZ2luX2VjEC0a",
			wantEscapedPath:  "/model/us.amazon.nova-pro-v1%3A0/converse",
			wantCanonicalURI: "/model/us.amazon.nova-pro-v1%253A0/converse",
		},
		{
			name:             "inference profile ARN with colons and slash",
			model:            "arn:aws:bedrock:eu-central-1:123456789012:inference-profile/eu.anthropic.claude-3-5-sonnet-20241022-v2:0",
			sessionToken:     "",
			wantEscapedPath:  "/model/arn%3Aaws%3Abedrock%3Aeu-central-1%3A123456789012%3Ainference-profile%2Feu.anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse",
			wantCanonicalURI: "/model/arn%253Aaws%253Abedrock%253Aeu-central-1%253A123456789012%253Ainference-profile%252Feu.anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := bedrockConverseEndpoint("https://bedrock-runtime.eu-central-1.amazonaws.com", tc.model)
			payload := []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")

			if got := req.URL.EscapedPath(); got != tc.wantEscapedPath {
				t.Fatalf("EscapedPath() = %q, want %q", got, tc.wantEscapedPath)
			}
			if got := awsCanonicalURI(req.URL); got != tc.wantCanonicalURI {
				t.Fatalf("awsCanonicalURI() = %q, want %q", got, tc.wantCanonicalURI)
			}

			creds := awsCredentials{
				AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
				SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				SessionToken:    tc.sessionToken,
			}
			if err := signAWSV4(req, payload, creds, "eu-central-1", "bedrock", fixedTime); err != nil {
				t.Fatalf("signAWSV4: %v", err)
			}

			wantSignedHeaders, wantSig := computeReferenceSigV4(
				http.MethodPost,
				tc.wantCanonicalURI,
				"",
				"bedrock-runtime.eu-central-1.amazonaws.com",
				"application/json",
				"20261204T101530Z",
				"20261204",
				"eu-central-1",
				"bedrock",
				creds.SecretAccessKey,
				creds.SessionToken,
				payload,
			)
			wantAuth := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261204/eu-central-1/bedrock/aws4_request, SignedHeaders=" + wantSignedHeaders + ", Signature=" + wantSig
			if gotAuth := req.Header.Get("Authorization"); gotAuth != wantAuth {
				t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", gotAuth, wantAuth)
			}
			if req.Header.Get("X-Amz-Date") != "20261204T101530Z" {
				t.Errorf("X-Amz-Date = %q", req.Header.Get("X-Amz-Date"))
			}
			if tc.sessionToken != "" {
				if req.Header.Get("X-Amz-Security-Token") != tc.sessionToken {
					t.Errorf("X-Amz-Security-Token = %q, want %q", req.Header.Get("X-Amz-Security-Token"), tc.sessionToken)
				}
			} else if req.Header.Get("X-Amz-Security-Token") != "" {
				t.Errorf("unexpected X-Amz-Security-Token header when sessionToken is empty")
			}
		})
	}
}

func TestBedrockNewClientProtocolAliasesAndDefaults(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("FABER_AWS_REGION", "")

	// Requires either BaseURL or AWS region.
	if _, err := NewClient(ClientConfig{Protocol: ProtocolBedrock}); err == nil {
		t.Fatal("expected error when both BaseURL and AWS region are empty")
	}

	// Allows empty APIKey and empty BaseURL when AWSRegion is configured.
	for _, proto := range []Protocol{ProtocolBedrock, "aws-bedrock", "bedrock-converse"} {
		cli, err := NewClient(ClientConfig{
			Protocol:  proto,
			AWSRegion: "eu-central-1",
		})
		if err != nil {
			t.Fatalf("NewClient(%q) with AWSRegion failed: %v", proto, err)
		}
		fb, ok := cli.(*FallbackClient)
		if !ok {
			t.Fatalf("expected *FallbackClient, got %T", cli)
		}
		bc, ok := fb.base.(*BedrockClient)
		if !ok {
			t.Fatalf("expected *BedrockClient, got %T", fb.base)
		}
		if bc.baseURL != "https://bedrock-runtime.eu-central-1.amazonaws.com" {
			t.Errorf("baseURL = %q, want eu-central-1 endpoint", bc.baseURL)
		}
		if bc.region != "eu-central-1" {
			t.Errorf("region = %q, want eu-central-1", bc.region)
		}
	}

	// Falls back to FABER_AWS_REGION when AWSRegion and BaseURL are empty.
	t.Setenv("FABER_AWS_REGION", "ap-southeast-1")
	cli, err := NewClient(ClientConfig{Protocol: ProtocolBedrock})
	if err != nil {
		t.Fatalf("NewClient with FABER_AWS_REGION: %v", err)
	}
	fb, ok := cli.(*FallbackClient)
	if !ok {
		t.Fatalf("expected *FallbackClient, got %T", cli)
	}
	bc, ok := fb.base.(*BedrockClient)
	if !ok {
		t.Fatalf("expected *BedrockClient, got %T", fb.base)
	}
	if bc.baseURL != "https://bedrock-runtime.ap-southeast-1.amazonaws.com" {
		t.Errorf("baseURL = %q", bc.baseURL)
	}

	// Extracts region from BaseURL host when AWSRegion is omitted.
	bcFromURL := NewBedrockClient(ClientConfig{
		Protocol: ProtocolBedrock,
		BaseURL:  "https://bedrock-runtime.us-west-2.amazonaws.com",
	})
	if bcFromURL.region != "us-west-2" {
		t.Errorf("region extracted from URL = %q, want us-west-2", bcFromURL.region)
	}
}

func TestBedrockCredentialResolutionOrderAndContainerCredsCaching(t *testing.T) {
	ctx := context.Background()

	// 1. Explicit AWSAccessKeyID + AWSSecretAccessKey beats APIKey and env.
	t.Setenv("AWS_ACCESS_KEY_ID", "ENV_AK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ENV_SK")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
	cExplicit := NewBedrockClient(ClientConfig{
		Protocol:           ProtocolBedrock,
		AWSRegion:          "us-east-1",
		AWSAccessKeyID:     "EXPLICIT_AK",
		AWSSecretAccessKey: "EXPLICIT_SK",
		AWSSessionToken:    "EXPLICIT_ST",
		APIKey:             "ABSK-bearer-ignored",
	})
	creds, bearer, err := cExplicit.resolveCredentials(ctx)
	if err != nil || bearer != "" || creds.AccessKeyID != "EXPLICIT_AK" || creds.SecretAccessKey != "EXPLICIT_SK" || creds.SessionToken != "EXPLICIT_ST" {
		t.Fatalf("explicit creds mismatch: creds=%+v bearer=%q err=%v", creds, bearer, err)
	}

	// 2. JSON APIKey (camelCase and AWS_* env-style keys).
	cJSON := NewBedrockClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: "us-east-1",
		APIKey:    `{"accessKeyId":"JSON_AK","secretAccessKey":"JSON_SK","sessionToken":"JSON_ST"}`,
	})
	creds, bearer, err = cJSON.resolveCredentials(ctx)
	if err != nil || bearer != "" || creds.AccessKeyID != "JSON_AK" || creds.SecretAccessKey != "JSON_SK" || creds.SessionToken != "JSON_ST" {
		t.Fatalf("JSON creds mismatch: creds=%+v bearer=%q err=%v", creds, bearer, err)
	}

	cJSONEnvStyle := NewBedrockClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: "us-east-1",
		APIKey:    `{"AWS_ACCESS_KEY_ID":"JSON_ENV_AK","AWS_SECRET_ACCESS_KEY":"JSON_ENV_SK","AWS_SESSION_TOKEN":"JSON_ENV_ST"}`,
	})
	creds, bearer, err = cJSONEnvStyle.resolveCredentials(ctx)
	if err != nil || bearer != "" || creds.AccessKeyID != "JSON_ENV_AK" || creds.SecretAccessKey != "JSON_ENV_SK" || creds.SessionToken != "JSON_ENV_ST" {
		t.Fatalf("JSON env-style creds mismatch: creds=%+v bearer=%q err=%v", creds, bearer, err)
	}

	// 3. Colon-delimited APIKey: ak:sk and ak:sk:st.
	cColon := NewBedrockClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: "us-east-1",
		APIKey:    "COLON_AK:COLON_SK:COLON_ST:extra",
	})
	creds, bearer, err = cColon.resolveCredentials(ctx)
	if err != nil || bearer != "" || creds.AccessKeyID != "COLON_AK" || creds.SecretAccessKey != "COLON_SK" || creds.SessionToken != "COLON_ST:extra" {
		t.Fatalf("colon creds mismatch: creds=%+v bearer=%q err=%v", creds, bearer, err)
	}

	// 4. Plain APIKey (Bedrock API bearer key such as ABSK prefix).
	cBearer := NewBedrockClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: "us-east-1",
		APIKey:    "ABSK-bedrock-api-key-123",
	})
	creds, bearer, err = cBearer.resolveCredentials(ctx)
	if err != nil || bearer != "ABSK-bedrock-api-key-123" || creds.AccessKeyID != "" {
		t.Fatalf("bearer creds mismatch: creds=%+v bearer=%q err=%v", creds, bearer, err)
	}

	// 5. EKS Pod Identity container credentials with token file and expiry caching (-2m skew).
	var fetches atomic.Int32
	var gotAuthHeader string
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tokenPath := filepath.Join(t.TempDir(), "eks-pod-identity-token")
	if err := os.WriteFile(tokenPath, []byte("pod-identity-jwt-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	credSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := fetches.Add(1)
		gotAuthHeader = r.Header.Get("Authorization")
		exp := now.Add(10 * time.Minute).Format(time.RFC3339)
		if n > 1 {
			exp = now.Add(30 * time.Minute).Format(time.RFC3339)
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{"AccessKeyId":"ASIA_POD_`+strconv.Itoa(int(n))+`","SecretAccessKey":"POD_SK","Token":"POD_TOK","Expiration":"`+exp+`"}`)
	}))
	defer credSrv.Close()

	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", credSrv.URL)
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", tokenPath)
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "")

	cPod := NewBedrockClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		AWSRegion: "eu-central-1",
	})
	cPod.now = func() time.Time { return now }

	// First fetch hits container credentials endpoint.
	creds1, _, err := cPod.resolveCredentials(ctx)
	if err != nil {
		t.Fatalf("first container creds fetch: %v", err)
	}
	if gotAuthHeader != "pod-identity-jwt-token" {
		t.Errorf("container auth header = %q, want exact token without Bearer prefix", gotAuthHeader)
	}
	if creds1.AccessKeyID != "ASIA_POD_1" || creds1.SessionToken != "POD_TOK" {
		t.Errorf("unexpected container creds: %+v", creds1)
	}

	// 7 minutes later (3m before expiration, outside 2m skew): served from cache.
	now = now.Add(7 * time.Minute)
	creds2, _, err := cPod.resolveCredentials(ctx)
	if err != nil {
		t.Fatalf("cached container creds fetch: %v", err)
	}
	if fetches.Load() != 1 || creds2.AccessKeyID != "ASIA_POD_1" {
		t.Fatalf("expected cached creds (fetches=%d, ak=%q)", fetches.Load(), creds2.AccessKeyID)
	}

	// 2 minutes later (1m before expiration, inside 2m skew): refreshes.
	now = now.Add(2 * time.Minute)
	creds3, _, err := cPod.resolveCredentials(ctx)
	if err != nil {
		t.Fatalf("refreshed container creds fetch: %v", err)
	}
	if fetches.Load() != 2 || creds3.AccessKeyID != "ASIA_POD_2" {
		t.Fatalf("expected refreshed creds (fetches=%d, ak=%q)", fetches.Load(), creds3.AccessKeyID)
	}

	// 6. Fallback to env AWS_ACCESS_KEY_ID and FABER_AWS_ACCESS_KEY_ID.
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AWS_ENV_AK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "AWS_ENV_SK")
	t.Setenv("AWS_SESSION_TOKEN", "AWS_ENV_ST")
	cEnv := NewBedrockClient(ClientConfig{Protocol: ProtocolBedrock, AWSRegion: "us-east-1"})
	creds, _, err = cEnv.resolveCredentials(ctx)
	if err != nil || creds.AccessKeyID != "AWS_ENV_AK" || creds.SessionToken != "AWS_ENV_ST" {
		t.Fatalf("AWS env creds mismatch: %+v err=%v", creds, err)
	}

	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("FABER_AWS_ACCESS_KEY_ID", "FABER_AK")
	t.Setenv("FABER_AWS_SECRET_ACCESS_KEY", "FABER_SK")
	creds, _, err = cEnv.resolveCredentials(ctx)
	if err != nil || creds.AccessKeyID != "FABER_AK" || creds.SecretAccessKey != "FABER_SK" {
		t.Fatalf("FABER env creds mismatch: %+v err=%v", creds, err)
	}
}

func TestBedrockConverseBearerAuthPromptCachingToolsAndUsage(t *testing.T) {
	var capturedPath string
	var capturedAuth string
	var capturedAmzDate string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.EscapedPath()
		capturedAuth = r.Header.Get("Authorization")
		capturedAmzDate = r.Header.Get("X-Amz-Date")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"output": {
				"message": {
					"role": "assistant",
					"content": [
						{"reasoningContent": {"reasoningText": {"text": "checking deployment status"}}},
						{"text": "calling k8s_get"},
						{"toolUse": {"toolUseId": "tu_1", "name": "k8s_get", "input": {"name": "nginx"}}}
					]
				}
			},
			"stopReason": "tool_use",
			"usage": {
				"inputTokens": 200,
				"outputTokens": 100,
				"cacheReadInputTokens": 800,
				"cacheWriteInputTokens": 50
			}
		}`)
	}))
	defer srv.Close()

	temp := 0.2
	client, err := NewClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		BaseURL:   srv.URL,
		APIKey:    "ABSK-test-bearer-token",
		AWSRegion: "eu-central-1",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Generate(context.Background(), Request{
		Model:         "eu.anthropic.claude-sonnet-4-20250514-v1:0",
		RepoStandards: "Keep Flux manifests valid.",
		SystemPrompt:  "Diagnose pod crashes.",
		Temperature:   &temp,
		Tools: []ToolDefinition{
			{Name: "z_tool", Description: "last"},
			{Name: "k8s_get", Description: "get resource"},
		},
		ToolChoice: &ToolChoice{Mode: "required"},
		Messages: []Message{
			{Role: RoleUser, Content: "first user line"},
			{Role: RoleUser, Content: "second user line"},
			{Role: RoleAssistant, Content: "checking", ToolCalls: []ToolCall{{ID: "c1", Name: "k8s_get", Arguments: json.RawMessage(`{"name":"api"}`)}}},
			{Role: RoleTool, ToolCallID: "c1", Content: "status: CrashLoopBackOff"},
			{Role: RoleTool, ToolCallID: "c2", Content: "events: OOMKilled"},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if capturedPath != "/model/eu.anthropic.claude-sonnet-4-20250514-v1%3A0/converse" {
		t.Errorf("request path = %q", capturedPath)
	}
	if capturedAuth != "Bearer ABSK-test-bearer-token" {
		t.Errorf("Authorization = %q, want Bearer token", capturedAuth)
	}
	if capturedAmzDate != "" {
		t.Errorf("unexpected X-Amz-Date %q when using Bedrock API bearer key", capturedAmzDate)
	}

	// Verify system blocks include cachePoint for Claude.
	sysBlocks, ok := capturedBody["system"].([]any)
	if !ok || len(sysBlocks) != 3 {
		t.Fatalf("expected 3 system blocks (2 texts + cachePoint), got %#v", capturedBody["system"])
	}
	cp := mustMap(t, mustMap(t, sysBlocks[2])["cachePoint"])
	if cp["type"] != "default" {
		t.Errorf("unexpected cachePoint: %#v", cp)
	}

	// Verify consecutive same-role messages merged cleanly (user -> assistant -> user).
	msgs := mustSlice(t, capturedBody["messages"])
	if len(msgs) != 3 {
		t.Fatalf("expected 3 alternating messages, got %#v", capturedBody["messages"])
	}
	if mustMap(t, msgs[0])["role"] != "user" || len(mustSlice(t, mustMap(t, msgs[0])["content"])) != 2 {
		t.Errorf("expected merged first user message with 2 blocks, got %#v", msgs[0])
	}
	if mustMap(t, msgs[1])["role"] != "assistant" || len(mustSlice(t, mustMap(t, msgs[1])["content"])) != 2 {
		t.Errorf("expected assistant message with text + toolUse, got %#v", msgs[1])
	}
	if mustMap(t, msgs[2])["role"] != "user" || len(mustSlice(t, mustMap(t, msgs[2])["content"])) != 2 {
		t.Errorf("expected merged toolResult user message with 2 blocks, got %#v", msgs[2])
	}

	// Verify tools sorted and toolChoice mapped to {"any":{}}.
	tc := mustMap(t, capturedBody["toolConfig"])
	tools := mustSlice(t, tc["tools"])
	firstSpec := mustMap(t, mustMap(t, tools[0])["toolSpec"])
	secondSpec := mustMap(t, mustMap(t, tools[1])["toolSpec"])
	if firstSpec["name"] != "k8s_get" || secondSpec["name"] != "z_tool" {
		t.Errorf("tools not sorted: %v, %v", firstSpec["name"], secondSpec["name"])
	}
	choice := mustMap(t, tc["toolChoice"])
	if _, hasAny := choice["any"]; !hasAny {
		t.Errorf("expected toolChoice.any for Mode=required, got %#v", choice)
	}

	// Verify response parsing and usage/pricing.
	if resp.Content != "calling k8s_get" || resp.ReasoningContent != "checking deployment status" {
		t.Errorf("content=%q reasoning=%q", resp.Content, resp.ReasoningContent)
	}
	if resp.FinishReason != "tool_use" {
		t.Errorf("FinishReason = %q", resp.FinishReason)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "tu_1" || resp.ToolCalls[0].Name != "k8s_get" {
		t.Errorf("unexpected ToolCalls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 1050 || resp.Usage.CachedTokens != 800 || resp.Usage.OutputTokens != 100 {
		t.Errorf("unexpected Usage: %+v", resp.Usage)
	}
	// Non-cached input = 250 * $3/1M = 0.00075, cached = 800 * $0.30/1M = 0.00024, output = 100 * $15/1M = 0.0015 -> total 0.00249.
	if math.Abs(resp.Usage.CostUSD-0.00249) > 1e-9 {
		t.Errorf("CostUSD = %v, want 0.00249", resp.Usage.CostUSD)
	}
}

func TestBedrockCachePointOmittedForNonCachingModels(t *testing.T) {
	models := []struct {
		model          string
		wantCachePoint bool
	}{
		{"eu.anthropic.claude-3-5-sonnet-20241022-v2:0", true},
		{"us.amazon.nova-pro-v1:0", true},
		{"amazon.nova-lite-v1:0", true},
		{"meta.llama3-3-70b-instruct-v1:0", false},
		{"us.deepseek.r1-v1:0", false},
		{"mistral.mistral-large-2407-v1:0", false},
	}

	for _, tc := range models {
		t.Run(tc.model, func(t *testing.T) {
			var capturedBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
					t.Errorf("decode: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				mustWrite(t, w, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}`)
			}))
			defer srv.Close()

			cli, err := NewClient(ClientConfig{
				Protocol:  ProtocolBedrock,
				BaseURL:   srv.URL,
				APIKey:    "ABSK-key",
				AWSRegion: "us-east-1",
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			_, err = cli.Generate(context.Background(), Request{
				Model:        tc.model,
				SystemPrompt: "Be concise.",
				Messages:     []Message{{Role: RoleUser, Content: "hello"}},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}

			sysBlocks := mustSlice(t, capturedBody["system"])
			hasCachePoint := false
			for _, blk := range sysBlocks {
				if _, ok := mustMap(t, blk)["cachePoint"]; ok {
					hasCachePoint = true
				}
			}
			if hasCachePoint != tc.wantCachePoint {
				t.Errorf("model %q cachePoint present=%v, want %v", tc.model, hasCachePoint, tc.wantCachePoint)
			}
		})
	}
}

func TestBedrockStructuredOutputSyntheticToolAndToolChoiceNone(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody = nil
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"output": {
				"message": {
					"role": "assistant",
					"content": [
						{"toolUse": {"toolUseId": "tu_s", "name": "audit_verdict", "input": {"decision": "APPROVE", "riskScore": 1}}}
					]
				}
			},
			"stopReason": "tool_use",
			"usage": {"inputTokens": 40, "outputTokens": 15}
		}`)
	}))
	defer srv.Close()

	cli, err := NewClient(ClientConfig{
		Protocol:  ProtocolBedrock,
		BaseURL:   srv.URL,
		APIKey:    "ABSK-key",
		AWSRegion: "us-east-1",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1. Structured JSON output via synthetic tool.
	resp, err := cli.Generate(context.Background(), Request{
		Model:    "us.amazon.nova-pro-v1:0",
		Messages: []Message{{Role: RoleUser, Content: "audit PR"}},
		ResponseFormat: &ResponseFormat{
			Type:   "json_schema",
			Name:   "audit_verdict",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string"},"riskScore":{"type":"integer"}},"required":["decision","riskScore"]}`),
		},
	})
	if err != nil {
		t.Fatalf("Generate structured: %v", err)
	}
	tc := mustMap(t, capturedBody["toolConfig"])
	choiceTool := mustMap(t, mustMap(t, tc["toolChoice"])["tool"])
	if choiceTool["name"] != "audit_verdict" {
		t.Errorf("expected forced synthetic tool audit_verdict, got %#v", choiceTool)
	}
	if resp.Content != `{"decision": "APPROVE", "riskScore": 1}` && resp.Content != `{"decision":"APPROVE","riskScore":1}` {
		t.Errorf("unexpected unwrapped structured content: %q", resp.Content)
	}
	if len(resp.ToolCalls) != 0 {
		t.Errorf("expected 0 exposed ToolCalls for synthetic structured tool, got %+v", resp.ToolCalls)
	}

	// 2. ToolChoice Mode="none" omits toolConfig completely.
	_, err = cli.Generate(context.Background(), Request{
		Model:      "us.amazon.nova-pro-v1:0",
		Messages:   []Message{{Role: RoleAssistant, Content: "starting assistant turn"}},
		Tools:      []ToolDefinition{{Name: "k8s_get", Description: "get"}},
		ToolChoice: &ToolChoice{Mode: "none"},
	})
	if err != nil {
		t.Fatalf("Generate toolChoice=none: %v", err)
	}
	if _, hasToolConfig := capturedBody["toolConfig"]; hasToolConfig {
		t.Errorf("expected toolConfig omitted when ToolChoice.Mode=none, got %#v", capturedBody["toolConfig"])
	}
	msgs := mustSlice(t, capturedBody["messages"])
	if len(msgs) != 2 || mustMap(t, msgs[0])["role"] != "user" || mustMap(t, msgs[1])["role"] != "assistant" {
		t.Errorf("expected prepended user message before assistant turn, got %#v", msgs)
	}
}

func TestBedrockFallbackOn429And5xxAndNoFallbackOn400(t *testing.T) {
	var pathsSeen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathsSeen = append(pathsSeen, r.URL.EscapedPath())
		if strings.Contains(r.URL.EscapedPath(), "primary") {
			w.WriteHeader(http.StatusTooManyRequests)
			mustWrite(t, w, `{"message":"ThrottlingException"}`)
			return
		}
		if strings.Contains(r.URL.EscapedPath(), "bad-request") {
			w.WriteHeader(http.StatusBadRequest)
			mustWrite(t, w, `{"message":"ValidationException"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{"output":{"message":{"role":"assistant","content":[{"text":"recovered"}]}},"stopReason":"end_turn","usage":{"inputTokens":20,"outputTokens":10}}`)
	}))
	defer srv.Close()

	cli, err := NewClient(ClientConfig{
		Protocol:           ProtocolBedrock,
		BaseURL:            srv.URL,
		AWSRegion:          "eu-central-1",
		AWSAccessKeyID:     "AKIA_TEST",
		AWSSecretAccessKey: "SECRET_TEST",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := cli.Generate(context.Background(), Request{
		Model:         "eu.anthropic.primary-v1:0",
		FallbackModel: "eu.amazon.nova-lite-v1:0",
		Messages:      []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Generate fallback: %v", err)
	}
	if !resp.UsedFallback || resp.Content != "recovered" {
		t.Errorf("expected UsedFallback=true and content=recovered, got %+v", resp)
	}
	if len(pathsSeen) != 2 {
		t.Fatalf("expected 2 requests, got %v", pathsSeen)
	}

	// 400 must not trigger fallback.
	pathsSeen = nil
	_, err = cli.Generate(context.Background(), Request{
		Model:         "eu.anthropic.bad-request-v1:0",
		FallbackModel: "eu.amazon.nova-lite-v1:0",
		Messages:      []Message{{Role: RoleUser, Content: "hi"}},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Provider != "bedrock" || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected bedrock 400 APIError, got %v", err)
	}
	if len(pathsSeen) != 1 {
		t.Errorf("expected 1 request without fallback on 400, got %v", pathsSeen)
	}
}

func TestBedrockPrefixStrippingReasoningAndPricing(t *testing.T) {
	prefixCases := []struct {
		in   string
		want string
	}{
		{"eu.anthropic.claude-3-5-sonnet-20241022-v2:0", "claude-3-5-sonnet-20241022-v2:0"},
		{"us.anthropic.claude-sonnet-4-20250514-v1:0", "claude-sonnet-4-20250514-v1:0"},
		{"apac.amazon.nova-pro-v1:0", "nova-pro-v1:0"},
		{"global.anthropic.claude-3-7-sonnet-20250219-v1:0", "claude-3-7-sonnet-20250219-v1:0"},
		{"meta.llama3-3-70b-instruct-v1:0", "llama3-3-70b-instruct-v1:0"},
		{"us.deepseek.r1-v1:0", "deepseek-r1-v1:0"},
		{"mistral.mistral-large-2407-v1:0", "mistral-large-2407-v1:0"},
		{"cohere.command-r-plus-v1:0", "command-r-plus-v1:0"},
		{"nvidia.nemotron-super-3-120b", "nemotron-super-3-120b"},
		{"mistral.devstral-2-123b", "devstral-2-123b"},
		{"qwen.qwen3-coder-30b-a3b-v1:0", "qwen3-coder-30b-a3b-v1:0"},
		{"qwen.qwen3-235b-a22b-2507-v1:0", "qwen3-235b-a22b-2507-v1:0"},
		{"openai.gpt-oss-120b-1:0", "gpt-oss-120b-1:0"},
		{"zai.glm-4.7-flash", "glm-4.7-flash"},
		{"minimax.minimax-m2.5", "minimax-m2.5"},
		{"arn:aws:bedrock:eu-central-1:123456789012:inference-profile/eu.anthropic.claude-haiku-4-5-20251001-v1:0", "claude-haiku-4-5-20251001-v1:0"},
	}
	for _, tc := range prefixCases {
		if got := stripProviderPrefix(tc.in); got != tc.want {
			t.Errorf("stripProviderPrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if !IsReasoningModel("eu.anthropic.claude-3-7-sonnet-20250219-v1:0") {
		t.Error("expected eu.anthropic.claude-3-7-sonnet to be recognized as reasoning model")
	}
	if !IsReasoningModel("us.deepseek.r1-v1:0") {
		t.Error("expected us.deepseek.r1-v1:0 to be recognized as reasoning model")
	}
	if !IsReasoningModel("qwen4-35b-a3b") {
		t.Error("expected qwen4-35b-a3b to be recognized as reasoning model")
	}

	pt := DefaultPriceTable()
	priceLookups := []string{
		"us.anthropic.claude-sonnet-4-20250514-v1:0",
		"eu.anthropic.claude-haiku-4-5-20251001-v1:0",
		"global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"apac.amazon.nova-pro-v1:0",
		"eu.amazon.nova-lite-v1:0",
		"us.amazon.nova-micro-v1:0",
		"meta.llama3-3-70b-instruct-v1:0",
		"us.meta.llama3-2-90b-instruct-v1:0",
		"us.deepseek.r1-v1:0",
		"eu.amazon.nova-2-lite-v1:0",
		"eu.mistral.pixtral-large-2502-v1:0",
		"global.moonshotai.kimi-k3",
		"nvidia.nemotron-super-3-120b",
		"mistral.devstral-2-123b",
		"qwen.qwen3-coder-30b-a3b-v1:0",
		"qwen.qwen3-235b-a22b-2507-v1:0",
		"qwen4-35b-a3b",
		"qwen/qwen4-35b-a3b",
		"openai.gpt-oss-120b-1:0",
		"zai.glm-4.7-flash",
		"minimax.minimax-m2.5",
	}
	for _, model := range priceLookups {
		if price, ok := pt.Lookup(model); !ok || price.InputPerMillion <= 0 || price.OutputPerMillion <= 0 {
			t.Errorf("expected positive pricing for %q, got ok=%v price=%+v", model, ok, price)
		}
	}
}

func TestBedrockMistralAndLlamaDowngradeNamedToolChoice(t *testing.T) {
	for _, model := range []string{
		"eu.mistral.pixtral-large-2502-v1:0",
		"mistral.mistral-large-2407-v1:0",
		"eu.meta.llama3-2-3b-instruct-v1:0",
	} {
		tc := buildBedrockToolChoice(model, &ToolChoice{Mode: "tool", Name: "get_pod_status"})
		if tc == nil || tc.Any == nil || tc.Tool != nil {
			t.Errorf("buildBedrockToolChoice(%q) = %+v, want Any without Tool", model, tc)
		}
	}
	for _, model := range []string{
		"eu.amazon.nova-pro-v1:0",
		"eu.anthropic.claude-haiku-4-5-20251001-v1:0",
	} {
		tc := buildBedrockToolChoice(model, &ToolChoice{Mode: "tool", Name: "get_pod_status"})
		if tc == nil || tc.Tool == nil || tc.Tool.Name != "get_pod_status" {
			t.Errorf("buildBedrockToolChoice(%q) = %+v, want named Tool get_pod_status", model, tc)
		}
	}
}

func TestSanitizeBedrockToolName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"bedrock-smoke_output", "bedrock_smoke_output"},
		{"oomkill-rightsizer.v1", "oomkill_rightsizer_v1"},
		{"", "structured_output"},
		{"123-alert", "t_123_alert"},
		{"valid_name_1", "valid_name_1"},
	}
	for _, tc := range cases {
		if got := sanitizeBedrockToolName(tc.in); got != tc.want {
			t.Errorf("sanitizeBedrockToolName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildBedrockMessagesSanitizesBlankTextAndEmptyToolUseNames(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: "inspect cluster"},
		{
			Role:    RoleAssistant,
			Content: "  \n\t ",
			ToolCalls: []ToolCall{
				{ID: "tu-1", Name: "", Arguments: json.RawMessage(`{"x":1}`)},
				{ID: "tu-2", Name: "bad tool.name!", Arguments: nil},
				{ID: "tu-3", Name: "k8s-list_v1", Arguments: json.RawMessage(`{}`)},
			},
		},
		{Role: RoleTool, ToolCallID: "tu-1", Content: "   "},
		{Role: RoleTool, ToolCallID: "tu-2", Content: "err"},
		{Role: RoleTool, ToolCallID: "tu-3", Content: `{"ok":true}`},
	}

	got := buildBedrockMessages(history)
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	assistant := got[1]
	if assistant.Role != "assistant" || len(assistant.Content) != 3 {
		t.Fatalf("assistant turn = %+v, want 3 toolUse blocks and no blank text block", assistant)
	}
	wantNames := []string{"invalid_tool", "bad_tool_name", "k8s-list_v1"}
	for i, want := range wantNames {
		if assistant.Content[i].ToolUse == nil {
			t.Fatalf("assistant block %d missing ToolUse", i)
		}
		if assistant.Content[i].ToolUse.Name != want {
			t.Errorf("assistant block %d toolUse.name = %q, want %q", i, assistant.Content[i].ToolUse.Name, want)
		}
	}
	toolTurn := got[2]
	if len(toolTurn.Content) != 3 || toolTurn.Content[0].ToolResult == nil || toolTurn.Content[0].ToolResult.Content[0].Text != "{}" {
		t.Fatalf("tool turn blank result not normalized to {}: %+v", toolTurn)
	}
}
