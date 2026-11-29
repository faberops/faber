package store

import (
	"fmt"
	"strings"
)

// prStatsAccumulator deduplicates pull request counts across runs that open and
// later update the same pull request (for example follow-up commits or PR review
// feedback runs). Rows must be fed in newest-first order (started_at DESC, id DESC)
// so each PR's latest recorded state and verification status wins.
type prStatsAccumulator struct {
	seenGlobal map[string]struct{}
	seenPolicy map[string]struct{}
	rowSeq     int
}

func newPRStatsAccumulator() *prStatsAccumulator {
	return &prStatsAccumulator{
		seenGlobal: map[string]struct{}{},
		seenPolicy: map[string]struct{}{},
	}
}

func (a *prStatsAccumulator) record(out *OverviewStats, ps *PolicySummary, repoName, prURL string, prNumber int, prVerified bool, prState string) {
	a.rowSeq++
	stateLower := strings.ToLower(strings.TrimSpace(prState))
	switch stateLower {
	case "skipped":
		out.PRs.Skipped++
		return
	case "failed":
		out.PRs.Failed++
		return
	}

	prURL = strings.TrimSpace(prURL)
	hasPR := prNumber > 0 || prURL != "" || stateLower == "open" || stateLower == "merged" || stateLower == "closed"
	if !hasPR {
		return
	}

	var key string
	switch {
	case prNumber > 0:
		key = fmt.Sprintf("num:%s#%d", strings.TrimSpace(repoName), prNumber)
	case prURL != "":
		key = "url:" + prURL
	default:
		key = fmt.Sprintf("row:%d", a.rowSeq)
	}

	if _, seen := a.seenGlobal[key]; !seen {
		a.seenGlobal[key] = struct{}{}
		switch stateLower {
		case "open":
			out.PRs.Open++
			out.PRs.Opened++
		case "merged":
			out.PRs.Merged++
			out.PRs.Opened++
		case "closed":
			out.PRs.Closed++
			out.PRs.Opened++
		default:
			out.PRs.Opened++
		}
		if prVerified {
			out.PRs.Verified++
		}
	}

	if ps != nil {
		polKey := ps.PolicyName + "\x00" + key
		if _, seen := a.seenPolicy[polKey]; !seen {
			a.seenPolicy[polKey] = struct{}{}
			switch stateLower {
			case "open":
				ps.PRsOpened++
			case "merged":
				ps.PRsMerged++
				ps.PRsOpened++
			case "closed":
				ps.PRsClosed++
				ps.PRsOpened++
			default:
				ps.PRsOpened++
			}
			if prVerified {
				ps.PRsVerified++
			}
		}
	}
}
