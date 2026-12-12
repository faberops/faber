package forgetypes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

const defaultMaxResponseBytes int64 = 256 * 1024

// HTTPError represents a non-OK HTTP response from a forge API.
type HTTPError struct {
	Provider   string
	Operation  string
	StatusCode int
	Body       []byte
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: %s returned HTTP %d", e.Provider, e.Operation, e.StatusCode)
}

// RepositoryMetadata verifies that a metadata request returned a repository.
type RepositoryMetadata struct {
	ID int64 `json:"id"`
}

// Validate checks that the provider returned a repository if the request succeeded.
func (m RepositoryMetadata) Validate(err error) error {
	if err != nil {
		return err
	}
	if m.ID <= 0 {
		return errors.New("forge: response did not contain repository metadata")
	}
	return nil
}

// HTTPRequest configures one shared forge JSON/raw HTTP call.
type HTTPRequest struct {
	Client      *http.Client
	Method      string
	URL         string
	Body        any
	SetHeaders  func(*http.Request)
	MaxBytes    int64
	OKStatuses  []int
	Provider    string
	Operation   string
	RedactToken string
}

// DoRaw executes an HTTP request, safely closes the body, and reads up to MaxBytes.
func DoRaw(ctx context.Context, req HTTPRequest) (status int, body []byte, err error) {
	var bodyReader io.Reader
	if req.Body != nil {
		raw, mErr := json.Marshal(req.Body)
		if mErr != nil {
			return 0, nil, fmt.Errorf("%s: marshal %s request: %w", req.Provider, req.Operation, mErr)
		}
		bodyReader = bytes.NewReader(raw)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: build %s request: %w", req.Provider, req.Operation, err)
	}
	if req.SetHeaders != nil {
		req.SetHeaders(httpReq)
	}
	if req.Body != nil && httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %s: %w", req.Provider, req.Operation, sanitizeIfToken(err, req.RedactToken))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s: read %s response: %w", req.Provider, req.Operation, sanitizeIfToken(err, req.RedactToken))
	}
	return resp.StatusCode, body, nil
}

// DoJSON executes an HTTP request, validates status against OKStatuses (default 200/201),
// and decodes JSON into out when out is non-nil.
func DoJSON(ctx context.Context, req HTTPRequest, out any) (int, error) {
	status, body, err := DoRaw(ctx, req)
	if err != nil {
		return status, err
	}
	okStatuses := req.OKStatuses
	if len(okStatuses) == 0 {
		okStatuses = []int{http.StatusOK, http.StatusCreated}
	}
	if !slices.Contains(okStatuses, status) {
		return status, &HTTPError{Provider: req.Provider, Operation: req.Operation, StatusCode: status, Body: body}
	}
	if out != nil && status != http.StatusNotFound && status != http.StatusNoContent && len(bytes.TrimSpace(body)) > 0 {
		if decErr := json.Unmarshal(body, out); decErr != nil {
			return status, fmt.Errorf("%s: decode %s response: %w", req.Provider, req.Operation, decErr)
		}
	}
	return status, nil
}

// MergeError preserves the forge response and classifies refusals from a merge call.
func MergeError(err error, token string) error {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return SanitizeError(err, token)
	}
	safe := *httpErr
	safe.Body = []byte(redactSecrets(string(httpErr.Body), token))
	err = &safe
	if msg := ExtractAPIMessage(safe.Body); msg != "" {
		err = fmt.Errorf("%w (%s)", err, msg)
	}
	switch safe.StatusCode {
	case http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %w", err, ErrMergeNotReady)
	default:
		return err
	}
}

// ExtractAPIMessage pulls a concise message from a JSON error body when present.
func ExtractAPIMessage(body []byte) string {
	var parsed struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if m := strings.TrimSpace(parsed.Message); m != "" {
			return m
		}
		if e := strings.TrimSpace(parsed.Error); e != "" {
			return e
		}
	}
	return ""
}

func sanitizeIfToken(err error, token string) error {
	if token == "" {
		return err
	}
	return SanitizeError(err, token)
}
