// Package fleet implements the Federated Fleet Hub/Spoke sync protocol and engine
// for decentralized multi-cluster Faber deployments.
package fleet

import (
	"fmt"
	"strings"
	"time"

	"github.com/faberops/faber/internal/store"
)

// Role identifies a Faber operator's federation topology mode.
type Role string

const (
	// RoleStandalone runs Faber as an independent single-cluster operator.
	RoleStandalone Role = "standalone"
	// RoleHub runs Faber as a central Federated Fleet Hub accepting spoke ingests.
	RoleHub Role = "hub"
	// RoleSpoke runs Faber as an autonomous spoke that pushes summaries and pulls commands outbound.
	RoleSpoke Role = "spoke"
)

// ParseRole parses and validates a federation role string. Empty input defaults to RoleStandalone.
func ParseRole(raw string) (Role, error) {
	switch Role(strings.ToLower(strings.TrimSpace(raw))) {
	case "", RoleStandalone:
		return RoleStandalone, nil
	case RoleHub:
		return RoleHub, nil
	case RoleSpoke:
		return RoleSpoke, nil
	default:
		return "", fmt.Errorf("fleet: invalid role %q (want standalone, hub, or spoke)", raw)
	}
}

const (
	// IngestPath is the Hub HTTP endpoint spokes POST heartbeats and run summaries to.
	IngestPath = "/api/v1/fleet/ingest"
	// CommandAckPathPrefix is the Hub HTTP path prefix for spoke command acknowledgements.
	CommandAckPathPrefix = "/api/v1/fleet/commands/"

	// DefaultStaleAfter is the heartbeat age after which a spoke cluster is reported stale.
	DefaultStaleAfter = 2 * time.Minute
	// DefaultSyncInterval is the default spoke-to-hub sync cadence.
	DefaultSyncInterval = 15 * time.Second
	// DefaultHTTPTimeout is the default per-request HTTP timeout for spoke sync calls.
	DefaultHTTPTimeout = 10 * time.Second
	// DefaultCommandPullLimit bounds how many pending commands a Hub returns per ingest.
	DefaultCommandPullLimit = 50
	// DefaultRunSyncLimit bounds how many recent local runs a Spoke sends per ingest.
	DefaultRunSyncLimit = 100

	maxFleetBodyBytes = 2 << 20 // 2 MiB
)

// ClusterSummary carries compact cluster-level operational counters in a spoke heartbeat.
type ClusterSummary struct {
	ActiveRuns       int     `json:"activeRuns"`
	PendingApprovals int     `json:"pendingApprovals"`
	Runs7d           int     `json:"runs7d"`
	Runs30d          int     `json:"runs30d"`
	TotalRuns        int     `json:"totalRuns"`
	CostUSD7d        float64 `json:"costUsd7d"`
	CostUSD30d       float64 `json:"costUsd30d"`
	TotalCostUSD     float64 `json:"totalCostUsd"`
	Paused           bool    `json:"paused"`
	PauseReason      string  `json:"pauseReason,omitempty"`
}

// IngestRequest is posted periodically by a SpokeSyncer to a HubService.
type IngestRequest struct {
	ClusterID   string                  `json:"clusterId"`
	DisplayName string                  `json:"displayName,omitempty"`
	Region      string                  `json:"region,omitempty"`
	Version     string                  `json:"version,omitempty"`
	Summary     ClusterSummary          `json:"summary"`
	Runs        []store.FleetRunSummary `json:"runs,omitempty"`
	SentAt      time.Time               `json:"sentAt,omitempty"`
}

// IngestResponse is returned by a HubService in response to a spoke heartbeat,
// delivering any pending outbound-pulled commands for that spoke.
type IngestResponse struct {
	ClusterID    string               `json:"clusterId"`
	AcceptedRuns int                  `json:"acceptedRuns"`
	ServerTime   time.Time            `json:"serverTime"`
	Commands     []store.FleetCommand `json:"commands"`
}

// AckRequest is posted by a SpokeSyncer after executing a pulled FleetCommand.
type AckRequest struct {
	ClusterID     string `json:"clusterId"`
	Action        string `json:"action,omitempty"`
	Status        string `json:"status"`
	ResultMessage string `json:"resultMessage,omitempty"`
}

// AckResponse confirms hub persistence of a spoke command acknowledgement.
type AckResponse struct {
	CommandID string `json:"commandId"`
	ClusterID string `json:"clusterId"`
	Status    string `json:"status"`
}
