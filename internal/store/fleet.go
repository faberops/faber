package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	defaultFleetRunLimit     = 200
	defaultFleetCommandLimit = 50
)

// Fleet cluster status values persisted in fleet_clusters.status.
const (
	// FleetClusterStatusOnline indicates the spoke cluster recently sent a heartbeat.
	FleetClusterStatusOnline = "online"
	// FleetClusterStatusStale indicates the spoke cluster has missed recent heartbeats.
	FleetClusterStatusStale = "stale"
	// FleetClusterStatusOffline indicates the spoke cluster is marked offline.
	FleetClusterStatusOffline = "offline"
)

// Fleet command action values persisted in fleet_commands.action.
const (
	// FleetCommandActionApprove approves a waiting checkpoint on a spoke cluster.
	FleetCommandActionApprove = "approve"
	// FleetCommandActionReject rejects a waiting checkpoint on a spoke cluster.
	FleetCommandActionReject = "reject"
	// FleetCommandActionPause enables the global kill switch on a spoke cluster.
	FleetCommandActionPause = "pause"
	// FleetCommandActionResume disables the global kill switch on a spoke cluster.
	FleetCommandActionResume = "resume"
)

// Fleet command lifecycle status values persisted in fleet_commands.status.
const (
	// FleetCommandStatusPending indicates the command is queued for spoke pickup.
	FleetCommandStatusPending = "pending"
	// FleetCommandStatusAcked indicates the spoke executed and acknowledged the command.
	FleetCommandStatusAcked = "acked"
	// FleetCommandStatusFailed indicates the spoke attempted the command and reported failure.
	FleetCommandStatusFailed = "failed"
)

// FleetCluster records a federated spoke cluster's registration and latest heartbeat.
type FleetCluster struct {
	ClusterID       string    `json:"clusterId"`
	DisplayName     string    `json:"displayName,omitempty"`
	Region          string    `json:"region,omitempty"`
	Version         string    `json:"version,omitempty"`
	Status          string    `json:"status"`
	SummaryJSON     string    `json:"summaryJson,omitempty"`
	LastHeartbeatAt time.Time `json:"lastHeartbeatAt"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// FleetRunSummary records a rolled-up RemediationRun summary ingested from a spoke cluster.
type FleetRunSummary struct {
	ClusterID     string    `json:"clusterId"`
	RunID         string    `json:"runId"`
	Namespace     string    `json:"namespace"`
	PolicyName    string    `json:"policyName"`
	Phase         string    `json:"phase"`
	Tier          int       `json:"tier"`
	CostUSD       float64   `json:"costUsd"`
	PRURL         string    `json:"prUrl,omitempty"`
	ApprovalState string    `json:"approvalState,omitempty"`
	SummaryJSON   string    `json:"summaryJson,omitempty"`
	StartedAt     time.Time `json:"startedAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// FleetCommand records an outbound-pulled remote control command queued on a hub for a spoke cluster.
type FleetCommand struct {
	ID            string     `json:"id"`
	ClusterID     string     `json:"clusterId"`
	RunID         string     `json:"runId,omitempty"`
	Action        string     `json:"action"`
	Actor         string     `json:"actor"`
	GroupsJSON    string     `json:"groupsJson,omitempty"`
	Comment       string     `json:"comment,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	Status        string     `json:"status"`
	ResultMessage string     `json:"resultMessage,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	AckedAt       *time.Time `json:"ackedAt,omitempty"`
}

// FleetRunFilter restricts ListFleetRuns queries.
type FleetRunFilter struct {
	ClusterID     string
	Phase         string
	ApprovalState string
	Limit         int
}

// FleetStore persists federated fleet cluster heartbeats, rolled-up run summaries
// and hub-to-spoke pull commands.
type FleetStore interface {
	UpsertFleetCluster(ctx context.Context, cluster *FleetCluster) error
	ListFleetClusters(ctx context.Context) ([]FleetCluster, error)
	UpsertFleetRunSummaries(ctx context.Context, clusterID string, runs []FleetRunSummary) error
	ListFleetRuns(ctx context.Context, filter FleetRunFilter) ([]FleetRunSummary, error)
	EnqueueFleetCommand(ctx context.Context, cmd *FleetCommand) error
	ListPendingFleetCommands(ctx context.Context, clusterID string, limit int) ([]FleetCommand, error)
	AckFleetCommand(ctx context.Context, commandID, clusterID, status, resultMsg string) error
}

func isValidFleetClusterStatus(status string) bool {
	switch status {
	case FleetClusterStatusOnline, FleetClusterStatusStale, FleetClusterStatusOffline:
		return true
	default:
		return false
	}
}

func isValidFleetCommandAction(action string) bool {
	switch action {
	case FleetCommandActionApprove, FleetCommandActionReject, FleetCommandActionPause, FleetCommandActionResume:
		return true
	default:
		return false
	}
}

func isValidFleetCommandStatus(status string) bool {
	switch status {
	case FleetCommandStatusPending, FleetCommandStatusAcked, FleetCommandStatusFailed:
		return true
	default:
		return false
	}
}

func isValidFleetAckStatus(status string) bool {
	return status == FleetCommandStatusAcked || status == FleetCommandStatusFailed
}

func normalizeJSONObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	return trimmed
}

func normalizeJSONArray(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "[]"
	}
	return trimmed
}

func marshalApprovalVotes(votes []ApprovalVote) (string, error) {
	if len(votes) == 0 {
		return "[]", nil
	}
	normalized := make([]ApprovalVote, len(votes))
	for i, v := range votes {
		normalized[i] = ApprovalVote{
			Actor:     strings.TrimSpace(v.Actor),
			DecidedAt: v.DecidedAt.UTC(),
			Comment:   v.Comment,
		}
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("store: marshal approval votes: %w", err)
	}
	return string(b), nil
}

func unmarshalApprovalVotes(raw string) ([]ApprovalVote, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return nil, nil
	}
	var votes []ApprovalVote
	if err := json.Unmarshal([]byte(trimmed), &votes); err != nil {
		return nil, fmt.Errorf("store: unmarshal approval votes: %w", err)
	}
	if len(votes) == 0 {
		return nil, nil
	}
	for i := range votes {
		votes[i].DecidedAt = votes[i].DecidedAt.UTC()
	}
	return votes, nil
}
