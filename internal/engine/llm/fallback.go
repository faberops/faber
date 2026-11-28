package llm

import (
	"context"
	"errors"
)

// FallbackClient wraps a Client and retries once with req.FallbackModel when
// the primary model returns a retryable HTTP status (429 or 5xx).
type FallbackClient struct {
	base Client
}

var _ Client = (*FallbackClient)(nil)

// NewFallbackClient wraps base with automatic fallback to req.FallbackModel.
func NewFallbackClient(base Client) *FallbackClient {
	return &FallbackClient{base: base}
}

// Generate calls the primary model and automatically falls back to
// req.FallbackModel when the primary fails with HTTP 429 or 5xx.
func (f *FallbackClient) Generate(ctx context.Context, req Request) (*Response, error) {
	resp, err := f.base.Generate(ctx, req)
	if err == nil {
		return resp, nil
	}

	if req.FallbackModel == "" || req.FallbackModel == req.Model {
		return nil, err
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.Retryable() {
		return nil, err
	}

	fallbackReq := req
	fallbackReq.Model = req.FallbackModel
	fallbackReq.FallbackModel = ""
	fbResp, fbErr := f.base.Generate(ctx, fallbackReq)
	if fbErr != nil {
		return nil, fbErr
	}
	fbResp.UsedFallback = true
	return fbResp, nil
}
