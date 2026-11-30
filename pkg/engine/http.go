package engine

import (
	"github.com/faberops/faber/internal/engine/httptool"
	"github.com/faberops/faber/internal/engine/runner"
)

// HTTP fetch sentinel errors returned by HTTPFetchToolkit operations.
var (
	ErrHTTPInvalidConfig         = httptool.ErrInvalidConfig
	ErrHTTPWildcardNotAllowed    = httptool.ErrWildcardNotAllowed
	ErrHTTPHostNotAllowed        = httptool.ErrHostNotAllowed
	ErrHTTPInvalidURL            = httptool.ErrInvalidURL
	ErrHTTPSchemeNotAllowed      = httptool.ErrSchemeNotAllowed
	ErrHTTPPrivateNetworkBlocked = httptool.ErrPrivateNetworkBlocked
)

// HTTPFetchConfig configures an allowlisted read-only HTTP GET toolkit.
type HTTPFetchConfig = httptool.Config

// HTTPFetchToolkit exposes the allowlisted SSRF-guarded http_fetch tool.
type HTTPFetchToolkit = httptool.Toolkit

// HTTPFetchRequest specifies parameters for http_fetch.
type HTTPFetchRequest = httptool.FetchRequest

// HTTPFetchResult holds the compact JSON result of http_fetch.
type HTTPFetchResult = httptool.FetchResult

// NewHTTPFetchToolkit validates cfg and constructs a guarded read-only HTTPFetchToolkit.
func NewHTTPFetchToolkit(cfg HTTPFetchConfig) (*HTTPFetchToolkit, error) {
	return httptool.NewToolkit(cfg)
}

// ToolsFromHTTPFetch adapts an HTTPFetchToolkit's http_fetch tool into Runner Tools.
func ToolsFromHTTPFetch(tk *HTTPFetchToolkit) []Tool {
	return runner.ToolsFromHTTPFetch(tk)
}
