package engine

import (
	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/engine/runner"
)

// OCI sentinel errors returned by OCIToolkit operations.
var (
	ErrOCIInvalidConfig         = ocitool.ErrInvalidConfig
	ErrOCIWildcardNotAllowed    = ocitool.ErrWildcardNotAllowed
	ErrOCIRegistryNotAllowed    = ocitool.ErrRegistryNotAllowed
	ErrOCIInvalidReference      = ocitool.ErrInvalidReference
	ErrOCIResponseTooLarge      = ocitool.ErrResponseTooLarge
	ErrOCINotFound              = ocitool.ErrNotFound
	ErrOCIPrivateNetworkBlocked = ocitool.ErrPrivateNetworkBlocked
)

// OCIConfig configures a read-only OCI Distribution Spec v2 registry toolkit.
type OCIConfig = ocitool.Config

// OCIRegistryCredentials holds optional static credentials for one OCI registry host.
type OCIRegistryCredentials = ocitool.RegistryCredentials

// OCIToolkit exposes allowlisted read-only OCI tag listing and digest resolution tools.
type OCIToolkit = ocitool.Toolkit

// OCIListTagsRequest specifies parameters for oci_list_tags.
type OCIListTagsRequest = ocitool.ListTagsRequest

// OCIListTagsResult holds the compact result of oci_list_tags.
type OCIListTagsResult = ocitool.ListTagsResult

// OCIResolveDigestRequest specifies parameters for oci_resolve_digest.
type OCIResolveDigestRequest = ocitool.ResolveDigestRequest

// OCIResolveDigestResult holds the compact result of oci_resolve_digest.
type OCIResolveDigestResult = ocitool.ResolveDigestResult

// OCIPlatformInfo describes one platform entry inside a multi-arch OCI index.
type OCIPlatformInfo = ocitool.PlatformInfo

// NewOCIToolkit validates cfg and constructs a guarded read-only OCIToolkit.
func NewOCIToolkit(cfg OCIConfig) (*OCIToolkit, error) {
	return ocitool.NewToolkit(cfg)
}

// ToolsFromOCI adapts an OCIToolkit's read-only tools (oci_list_tags and
// oci_resolve_digest) into Runner Tools.
func ToolsFromOCI(tk *OCIToolkit) []Tool {
	return runner.ToolsFromOCI(tk)
}
