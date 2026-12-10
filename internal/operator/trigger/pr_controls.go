package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/upgrades"
)

// PRForgeFactory builds a forge.Client for repository-scoped PR trigger operations
// such as collaborator permission checks, PR metadata hydration, and skipped commit statuses.
type PRForgeFactory func(ctx context.Context, repo *faberv1beta1.Repository) (forge.Client, error)

// parsedPREvent holds normalized pull request and PR comment webhook metadata.
type parsedPREvent struct {
	IsPREvent        bool
	IsCommentEvent   bool
	IsCommentCommand bool
	MatchedCommand   string
	CommandVerb      string
	Commenter        string
	CommentBody      string
	Number           int
	HeadSHA          string
	HeadRef          string
	BaseRef          string
	Author           string
	IsFork           bool
	Draft            bool
	Title            string
	Body             string
	Action           string
	Labels           []string
	Paths            []string
}

func (p parsedPREvent) mode() string {
	switch strings.ToLower(strings.TrimSpace(p.CommandVerb)) {
	case "fix":
		return "fix"
	case "review":
		return "review"
	default:
		if p.CommandVerb != "" {
			return strings.ToLower(strings.TrimSpace(p.CommandVerb))
		}
		return "review"
	}
}

func (p parsedPREvent) toCELMap() map[string]any {
	labels := p.Labels
	if labels == nil {
		labels = []string{}
	}
	paths := p.Paths
	if paths == nil {
		paths = []string{}
	}
	verifiedRun, verifiedDigest, hasVerifiedMarker := upgrades.ParseVerifiedRunMarker(p.Body)
	return map[string]any{
		"number":            p.Number,
		"headSHA":           p.HeadSHA,
		"headRef":           p.HeadRef,
		"baseRef":           p.BaseRef,
		"author":            p.Author,
		"isFork":            p.IsFork,
		"draft":             p.Draft,
		"title":             p.Title,
		"labels":            labels,
		"paths":             paths,
		"action":            p.Action,
		"command":           p.MatchedCommand,
		"commenter":         p.Commenter,
		"mode":              p.mode(),
		"hasVerifiedMarker": hasVerifiedMarker,
		"verifiedRun":       verifiedRun,
		"verifiedDigest":    verifiedDigest,
	}
}

// parsePRWebhookEvent extracts normalized PR and PR-comment metadata from GitHub,
// GitLab, Gitea/Forgejo, or normalized generic webhook payloads.
func parsePRWebhookEvent(headers http.Header, eventMap map[string]any, controls *faberv1beta1.PRTriggerControls) parsedPREvent {
	if eventMap == nil {
		return parsedPREvent{}
	}

	ghEvent := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		headers.Get("X-GitHub-Event"),
		headers.Get("X-Gitea-Event"),
		headers.Get("X-Forgejo-Event"),
	)))
	glEvent := strings.ToLower(strings.TrimSpace(headers.Get("X-Gitlab-Event")))
	objKind := strings.ToLower(mapStringField(eventMap, "object_kind"))

	var out parsedPREvent
	out.Action = strings.ToLower(mapStringField(eventMap, "action"))

	switch {
	case ghEvent == "issue_comment" || ghEvent == "pull_request_review_comment":
		out = parseGitHubStylePRComment(eventMap, out.Action)
	case ghEvent == "pull_request":
		out = parseGitHubStylePullRequest(eventMap, out.Action)
	case glEvent == "note hook" || objKind == "note":
		out = parseGitLabMRComment(eventMap)
	case glEvent == "merge request hook" || objKind == "merge_request":
		out = parseGitLabMergeRequest(eventMap)
	default:
		// Generic normalized payloads (for example tests or custom relays).
		if _, hasComment := eventMap["comment"].(map[string]any); hasComment {
			out = parseGitHubStylePRComment(eventMap, out.Action)
		} else if _, hasPR := eventMap["pull_request"].(map[string]any); hasPR {
			out = parseGitHubStylePullRequest(eventMap, out.Action)
		} else if prMap, hasNormPR := eventMap["pr"].(map[string]any); hasNormPR {
			out = parseNormalizedPRMap(prMap, out.Action)
		}
	}

	if out.IsCommentEvent && controls != nil && len(controls.CommentCommands) > 0 {
		if cmd, verb, ok := matchCommentCommand(out.CommentBody, controls.CommentCommands); ok {
			out.IsCommentCommand = true
			out.MatchedCommand = cmd
			out.CommandVerb = verb
		}
	}

	return out
}

func parseGitHubStylePullRequest(eventMap map[string]any, action string) parsedPREvent {
	prMap, ok := eventMap["pull_request"].(map[string]any)
	if !ok || prMap == nil {
		return parsedPREvent{}
	}
	out := parsedPREvent{
		IsPREvent: true,
		Action:    action,
		Number:    extractPositiveInt(prMap["number"]),
		Title:     mapStringField(prMap, "title"),
		Body:      mapStringField(prMap, "body"),
		Draft:     mapBoolField(prMap, "draft"),
		Labels:    extractLabelNames(prMap["labels"]),
		Paths:     extractStringSliceField(eventMap, "paths", "changed_files", "files"),
	}
	if out.Number == 0 {
		out.Number = extractPositiveInt(eventMap["number"])
	}
	if len(out.Paths) == 0 {
		out.Paths = extractStringSliceField(prMap, "paths", "changed_files", "files")
	}
	if userMap, ok := prMap["user"].(map[string]any); ok {
		out.Author = mapStringField(userMap, "login")
	}
	var headRepoFull, baseRepoFull string
	if headMap, ok := prMap["head"].(map[string]any); ok {
		out.HeadSHA = mapStringField(headMap, "sha")
		out.HeadRef = mapStringField(headMap, "ref")
		if headRepo, ok := headMap["repo"].(map[string]any); ok {
			headRepoFull = mapStringField(headRepo, "full_name")
		}
	}
	if baseMap, ok := prMap["base"].(map[string]any); ok {
		out.BaseRef = mapStringField(baseMap, "ref")
		if baseRepo, ok := baseMap["repo"].(map[string]any); ok {
			baseRepoFull = mapStringField(baseRepo, "full_name")
		}
	}
	if headRepoFull != "" && baseRepoFull != "" && !strings.EqualFold(headRepoFull, baseRepoFull) {
		out.IsFork = true
	}
	if mapBoolField(prMap, "isFork") {
		out.IsFork = true
	}
	return out
}

func parseGitHubStylePRComment(eventMap map[string]any, action string) parsedPREvent {
	commentMap, ok := eventMap["comment"].(map[string]any)
	if !ok || commentMap == nil {
		return parsedPREvent{}
	}
	// Only handle newly created comments.
	if action != "" && action != "created" {
		return parsedPREvent{}
	}

	out := parsedPREvent{
		Action:      action,
		CommentBody: mapStringField(commentMap, "body"),
	}
	if userMap, ok := commentMap["user"].(map[string]any); ok {
		out.Commenter = mapStringField(userMap, "login")
	}

	if prMap, ok := eventMap["pull_request"].(map[string]any); ok && prMap != nil {
		pr := parseGitHubStylePullRequest(eventMap, action)
		pr.IsCommentEvent = true
		pr.CommentBody = out.CommentBody
		pr.Commenter = out.Commenter
		return pr
	}

	if issueMap, ok := eventMap["issue"].(map[string]any); ok && issueMap != nil {
		// Plain issue comments without issue.pull_request are NOT pull request comments.
		if _, isPR := issueMap["pull_request"]; !isPR {
			return parsedPREvent{}
		}
		out.IsPREvent = true
		out.IsCommentEvent = true
		out.Number = extractPositiveInt(issueMap["number"])
		out.Title = mapStringField(issueMap, "title")
		out.Labels = extractLabelNames(issueMap["labels"])
		if userMap, ok := issueMap["user"].(map[string]any); ok {
			out.Author = mapStringField(userMap, "login")
		}
		return out
	}

	return parsedPREvent{}
}

func parseGitLabMergeRequest(eventMap map[string]any) parsedPREvent {
	attrs, ok := eventMap["object_attributes"].(map[string]any)
	if !ok || attrs == nil {
		return parsedPREvent{}
	}
	out := parsedPREvent{
		IsPREvent: true,
		Action:    strings.ToLower(mapStringField(attrs, "action")),
		Number:    extractPositiveInt(attrs["iid"]),
		HeadRef:   mapStringField(attrs, "source_branch"),
		BaseRef:   mapStringField(attrs, "target_branch"),
		Title:     mapStringField(attrs, "title"),
		Body:      mapStringField(attrs, "description"),
		Draft:     mapBoolField(attrs, "work_in_progress") || mapBoolField(attrs, "draft"),
		Labels:    extractLabelNames(eventMap["labels"]),
		Paths:     extractStringSliceField(eventMap, "paths", "files"),
	}
	if lastCommit, ok := attrs["last_commit"].(map[string]any); ok {
		out.HeadSHA = mapStringField(lastCommit, "id")
	}
	if userMap, ok := eventMap["user"].(map[string]any); ok {
		out.Author = mapStringField(userMap, "username")
	}
	sourceID := extractPositiveInt(attrs["source_project_id"])
	targetID := extractPositiveInt(attrs["target_project_id"])
	if sourceID > 0 && targetID > 0 && sourceID != targetID {
		out.IsFork = true
	}
	return out
}

func parseGitLabMRComment(eventMap map[string]any) parsedPREvent {
	mrMap, ok := eventMap["merge_request"].(map[string]any)
	if !ok || mrMap == nil {
		return parsedPREvent{}
	}
	attrs, ok := eventMap["object_attributes"].(map[string]any)
	if !ok || attrs == nil {
		return parsedPREvent{}
	}
	out := parsedPREvent{
		IsPREvent:      true,
		IsCommentEvent: true,
		Action:         "created",
		Number:         extractPositiveInt(mrMap["iid"]),
		HeadRef:        mapStringField(mrMap, "source_branch"),
		BaseRef:        mapStringField(mrMap, "target_branch"),
		Title:          mapStringField(mrMap, "title"),
		CommentBody:    mapStringField(attrs, "note"),
		Labels:         extractLabelNames(mrMap["labels"]),
	}
	if lastCommit, ok := mrMap["last_commit"].(map[string]any); ok {
		out.HeadSHA = mapStringField(lastCommit, "id")
	}
	if userMap, ok := eventMap["user"].(map[string]any); ok {
		out.Commenter = mapStringField(userMap, "username")
	}
	return out
}

func parseNormalizedPRMap(prMap map[string]any, action string) parsedPREvent {
	out := parsedPREvent{
		IsPREvent: true,
		Action:    firstNonEmpty(mapStringField(prMap, "action"), action),
		Number:    extractPositiveInt(prMap["number"]),
		HeadSHA:   firstNonEmpty(mapStringField(prMap, "headSHA"), mapStringField(prMap, "head_sha")),
		HeadRef:   firstNonEmpty(mapStringField(prMap, "headRef"), mapStringField(prMap, "head_ref")),
		BaseRef:   firstNonEmpty(mapStringField(prMap, "baseRef"), mapStringField(prMap, "base_ref")),
		Author:    mapStringField(prMap, "author"),
		IsFork:    mapBoolField(prMap, "isFork") || mapBoolField(prMap, "is_fork"),
		Draft:     mapBoolField(prMap, "draft"),
		Title:     mapStringField(prMap, "title"),
		Body:      mapStringField(prMap, "body"),
		Labels:    extractLabelNames(prMap["labels"]),
		Paths:     extractStringSliceField(prMap, "paths", "files"),
	}
	if body := mapStringField(prMap, "commentBody"); body != "" {
		out.IsCommentEvent = true
		out.CommentBody = body
		out.Commenter = mapStringField(prMap, "commenter")
	}
	return out
}

// matchCommentCommand matches any configured command (for example "@faberops-bot review"
// or "@faberops-bot fix") at the start of a non-quoted, non-code-fenced comment line.
func matchCommentCommand(body string, allowedCommands []string) (command, verb string, ok bool) {
	if strings.TrimSpace(body) == "" || len(allowedCommands) == 0 {
		return "", "", false
	}
	inCodeFence := false
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inCodeFence = !inCodeFence
			continue
		}
		if inCodeFence || line == "" || strings.HasPrefix(line, ">") {
			continue
		}
		lowerLine := strings.ToLower(line)
		for _, allowed := range allowedCommands {
			canonical := strings.TrimSpace(allowed)
			if canonical == "" {
				continue
			}
			lowerCmd := strings.ToLower(canonical)
			if lowerLine == lowerCmd {
				return canonical, extractCommandVerb(canonical), true
			}
			if strings.HasPrefix(lowerLine, lowerCmd) {
				next := lowerLine[len(lowerCmd)]
				if next == ' ' || next == '\t' || next == '\r' || next == ':' || next == ',' || next == '.' || next == '!' {
					return canonical, extractCommandVerb(canonical), true
				}
			}
		}
	}
	return "", "", false
}

func extractCommandVerb(cmd string) string {
	fields := strings.Fields(strings.TrimSpace(cmd))
	if len(fields) >= 2 {
		return strings.ToLower(fields[1])
	}
	return ""
}

func extractPositiveInt(raw any) int {
	switch v := raw.(type) {
	case float64:
		if int(v) > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if int(v) > 0 {
			return int(v)
		}
	case json.Number:
		if parsed, err := v.Int64(); err == nil && parsed > 0 {
			return int(parsed)
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

func mapBoolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key].(bool)
	return ok && v
}

func extractLabelNames(raw any) []string {
	list, ok := raw.([]any)
	if !ok {
		if strList, ok := raw.([]string); ok {
			out := make([]string, 0, len(strList))
			for _, s := range strList {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			return out
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		switch tv := item.(type) {
		case string:
			if trimmed := strings.TrimSpace(tv); trimmed != "" {
				out = append(out, trimmed)
			}
		case map[string]any:
			if name := firstNonEmpty(mapStringField(tv, "name"), mapStringField(tv, "title")); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

func extractStringSliceField(m map[string]any, keys ...string) []string {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch tv := raw.(type) {
		case []string:
			out := make([]string, 0, len(tv))
			for _, s := range tv {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			if len(out) > 0 {
				return out
			}
		case []any:
			out := make([]string, 0, len(tv))
			for _, item := range tv {
				switch iv := item.(type) {
				case string:
					if trimmed := strings.TrimSpace(iv); trimmed != "" {
						out = append(out, trimmed)
					}
				case map[string]any:
					if p := firstNonEmpty(mapStringField(iv, "filename"), mapStringField(iv, "path")); p != "" {
						out = append(out, p)
					}
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return nil
}

func (h *WebhookHandler) resolvePrimaryRepoForge(ctx context.Context, auto *faberv1beta1.Automation) (forge.Client, error) {
	if auto == nil {
		return nil, errors.New("trigger: automation is nil")
	}
	var repo *faberv1beta1.Repository
	for _, ref := range auto.Spec.RepositoryRefs {
		if strings.TrimSpace(ref.Name) == "" {
			continue
		}
		var r faberv1beta1.Repository
		if err := h.secretReader().Get(ctx, types.NamespacedName{
			Namespace: auto.Namespace,
			Name:      strings.TrimSpace(ref.Name),
		}, &r); err == nil {
			repo = &r
			break
		}
	}
	if repo == nil {
		return nil, errors.New("trigger: automation has no readable repositoryRef for PR forge operations")
	}
	if h.forgeFactory != nil {
		return h.forgeFactory(ctx, repo)
	}
	drv, err := forge.NewFromRepository(ctx, h.secretReader(), repo, nil, h.metrics, h.now)
	if err != nil {
		return nil, err
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		return nil, errors.New("trigger: forge driver does not implement Client")
	}
	return fc, nil
}

// verifyPRCommentCommand enforces collaborator permission checks on PR comment
// commands and hydrates headSHA/headRef/baseRef/author from the forge when needed.
// Always fails closed on missing credentials, unknown users, or permission errors.
func (h *WebhookHandler) verifyPRCommentCommand(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	route webhookRoute,
	prEv *parsedPREvent,
) (httpStatus int, denyPayload map[string]any) {
	commenter := strings.TrimSpace(prEv.Commenter)
	if commenter == "" {
		return http.StatusForbidden, map[string]any{
			"status": "denied",
			"reason": "unauthorized_commenter",
		}
	}
	fc, err := h.resolvePrimaryRepoForge(ctx, auto)
	if err != nil || fc == nil {
		h.logger.Warn("refusing PR comment command because forge client is unavailable",
			slog.String("automation", auto.Name),
			slog.String("command", prEv.MatchedCommand),
			slog.String("commenter", commenter),
			slog.Any("error", err),
		)
		return http.StatusForbidden, map[string]any{
			"status":    "denied",
			"reason":    "permission_check_unavailable",
			"commenter": commenter,
		}
	}

	perm, permErr := fc.CheckCollaboratorPermission(ctx, commenter)
	if permErr != nil || !forge.CanTriggerCommand(perm) {
		h.logger.Warn("refusing PR comment command from unauthorized commenter",
			slog.String("automation", auto.Name),
			slog.String("command", prEv.MatchedCommand),
			slog.String("commenter", commenter),
			slog.String("permission", string(perm)),
			slog.Any("error", permErr),
		)
		if h.audit != nil {
			h.audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventTriggerDropped,
				Namespace: auto.Namespace,
				Policy:    auto.Name,
				Actor:     commenter,
				Outcome:   "denied",
				Reason:    "unauthorized_commenter",
				Details: map[string]any{
					"trigger":    route.triggerName,
					"prNumber":   prEv.Number,
					"command":    prEv.MatchedCommand,
					"permission": string(perm),
				},
			})
		}
		return http.StatusForbidden, map[string]any{
			"status":     "denied",
			"reason":     "unauthorized_commenter",
			"commenter":  commenter,
			"permission": string(perm),
		}
	}

	if prEv.Number > 0 && (prEv.HeadSHA == "" || prEv.HeadRef == "" || prEv.Author == "") {
		if info, infoErr := fc.GetPullRequestInfo(ctx, prEv.Number); infoErr == nil && info != nil {
			if prEv.HeadSHA == "" {
				prEv.HeadSHA = strings.TrimSpace(info.HeadSHA)
			}
			if prEv.HeadRef == "" {
				prEv.HeadRef = strings.TrimSpace(info.HeadRef)
			}
			if prEv.BaseRef == "" {
				prEv.BaseRef = strings.TrimSpace(info.BaseRef)
			}
			if prEv.Author == "" {
				prEv.Author = strings.TrimSpace(info.Author)
			}
		}
	}
	return 0, nil
}

// checkVerifiedUpgradePRSuppression detects Faber's own atomic upgrade pull
// requests stamped with <!-- faber-verified-run: <run-name> digest=<sha256> -->
// and verifies that the referenced AutomationRun's verdict digest AND recorded
// PR head commit SHA match the incoming PR's current HeadSHA. Subsequent human
// pushes on top of a Faber PR have a different HeadSHA and are NOT suppressed.
// Human PRs, Renovate/Dependabot PRs, external agent PRs, or forged markers
// fail closed and are NOT suppressed.
func (h *WebhookHandler) checkVerifiedUpgradePRSuppression(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	prEv *parsedPREvent,
) (suppressed bool, runName string, verdictDigest string) {
	if auto == nil || prEv == nil || !prEv.IsPREvent || prEv.IsCommentCommand {
		return false, "", ""
	}
	if strings.TrimSpace(prEv.HeadSHA) == "" {
		return false, "", ""
	}

	body := prEv.Body
	if body == "" && hasLabelFold(prEv.Labels, upgrades.VerifiedUpgradeLabel) && prEv.Number > 0 {
		if fc, err := h.resolvePrimaryRepoForge(ctx, auto); err == nil && fc != nil {
			if info, infoErr := fc.GetPullRequestInfo(ctx, prEv.Number); infoErr == nil && info != nil {
				body = info.Body
				prEv.Body = info.Body
			}
		}
	}

	rn, digest, ok := upgrades.ParseVerifiedRunMarker(body)
	if !ok {
		return false, "", ""
	}

	headSHA := strings.TrimSpace(prEv.HeadSHA)

	// 1. Verify against live AutomationRun in the same namespace.
	if h.k8sClient != nil {
		var run faberv1beta1.AutomationRun
		if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: rn}, &run); err == nil {
			if run.Status.Evidence != nil && run.Status.PR != nil {
				storedDigest := upgrades.NormalizeDigestHex(run.Status.Evidence.VerdictDigest)
				storedSHA := strings.TrimSpace(run.Status.PR.CommitSHA)
				if storedDigest != "" && storedDigest == digest && storedSHA != "" && strings.EqualFold(storedSHA, headSHA) {
					return true, rn, run.Status.Evidence.VerdictDigest
				}
			}
			// Run exists in cluster, but either digest or head SHA does not match
			// (for example a human pushed a follow-up commit). Do not suppress!
			return false, "", ""
		}
	}

	// 2. Fallback: verify against store.Run if the AutomationRun CR was pruned by retention.
	if h.store != nil {
		if stRun, err := h.store.GetRun(ctx, rn); err == nil && stRun != nil {
			if stRun.Namespace == auto.Namespace &&
				strings.TrimSpace(stRun.PRCommitSHA) != "" &&
				strings.EqualFold(strings.TrimSpace(stRun.PRCommitSHA), headSHA) &&
				strings.Contains(strings.ToLower(stRun.OutputJSON), digest) {
				return true, rn, "sha256:" + digest
			}
		}
	}

	return false, "", ""
}

func hasLabelFold(labels []string, target string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), target) {
			return true
		}
	}
	return false
}

// postPRSkippedCommitStatus emits a success commit status ("skipped") when a PR
// webhook is excluded at $0 by CEL match rules and postSkippedStatus is enabled.
func (h *WebhookHandler) postPRSkippedCommitStatus(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	controls *faberv1beta1.PRTriggerControls,
	prEv parsedPREvent,
) bool {
	if controls == nil || !controls.PostSkippedStatus || strings.TrimSpace(prEv.HeadSHA) == "" {
		return false
	}
	fc, err := h.resolvePrimaryRepoForge(ctx, auto)
	if err != nil || fc == nil {
		h.logger.Warn("unable to post skipped PR commit status: forge client unavailable",
			slog.String("automation", auto.Name),
			slog.Int("pr_number", prEv.Number),
			slog.Any("error", err),
		)
		return false
	}
	statusCtx := controls.EffectiveCommitStatusContext()
	if _, err := fc.SetCommitStatus(ctx, forge.CommitStatusRequest{
		SHA:         prEv.HeadSHA,
		Context:     statusCtx,
		State:       forge.CommitStatusStateSuccess,
		Description: "skipped",
	}); err != nil {
		h.logger.Warn("failed to post skipped PR commit status",
			slog.String("automation", auto.Name),
			slog.Int("pr_number", prEv.Number),
			slog.String("context", statusCtx),
			slog.Any("error", err),
		)
		return false
	}
	return true
}

// coalesceSettlingPRRun checks for an existing non-command Pending/Settling run
// for the same PR and updates its settle deadline, head SHA, and input payload
// in place to debounce rapid pushes and rebases.
func (h *WebhookHandler) coalesceSettlingPRRun(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	prEv parsedPREvent,
	dedupeKey string,
	inputJSON []byte,
	settle time.Duration,
) (runName string, settleUntil time.Time, coalesced bool, err error) {
	if settle <= 0 || prEv.Number <= 0 {
		return "", time.Time{}, false, nil
	}
	var list faberv1beta1.AutomationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return "", time.Time{}, false, err
	}
	prNumStr := strconv.Itoa(prEv.Number)
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != auto.Name {
			continue
		}
		if r.Annotations != nil && strings.TrimSpace(r.Annotations[faberv1beta1.AnnotationPRCommand]) != "" {
			continue
		}
		matchesPR := (r.Annotations != nil && strings.TrimSpace(r.Annotations[faberv1beta1.AnnotationPRNumber]) == prNumStr) ||
			(dedupeKey != "" && r.Spec.DedupeKey == dedupeKey)
		if !matchesPR {
			continue
		}
		if r.Status.Phase != "" && r.Status.Phase != faberv1beta1.RunPhasePending && r.Status.Phase != faberv1beta1.RunPhaseSettling {
			continue
		}

		updated := r.DeepCopy()
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		newDeadline := h.now().UTC().Add(settle)
		updated.Annotations[faberv1beta1.AnnotationPRNumber] = prNumStr
		updated.Annotations[faberv1beta1.AnnotationPRSettleUntil] = newDeadline.Format(time.RFC3339Nano)
		if prEv.HeadSHA != "" {
			updated.Annotations[faberv1beta1.AnnotationPRHeadSHA] = prEv.HeadSHA
		}
		if prEv.HeadRef != "" {
			updated.Annotations[faberv1beta1.AnnotationPRHeadRef] = prEv.HeadRef
		}
		// AutomationRun.spec is immutable once created (CEL rule); only update
		// mutable PR annotations (settle deadline, head SHA/ref) when coalescing.
		_ = inputJSON
		if err := h.k8sClient.Update(ctx, updated); err != nil {
			return "", time.Time{}, false, err
		}
		return updated.Name, newDeadline, true, nil
	}
	return "", time.Time{}, false, nil
}

// countRunsForPR counts non-skipped, non-cancelled runs previously created for
// the given PR number across Kubernetes and the run store (deduplicated by run name).
func (h *WebhookHandler) countRunsForPR(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	prNumber int,
	dedupeKey string,
) (int, error) {
	if prNumber <= 0 {
		return 0, nil
	}
	seen := make(map[string]struct{})
	prNumStr := strconv.Itoa(prNumber)

	var list faberv1beta1.AutomationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return 0, err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != auto.Name {
			continue
		}
		if r.Status.Phase == faberv1beta1.RunPhaseSkipped || r.Status.Phase == faberv1beta1.RunPhaseCancelled {
			continue
		}
		matchesPR := (r.Annotations != nil && strings.TrimSpace(r.Annotations[faberv1beta1.AnnotationPRNumber]) == prNumStr) ||
			(dedupeKey != "" && r.Spec.DedupeKey == dedupeKey)
		if !matchesPR {
			continue
		}
		key := strings.TrimSpace(r.Status.TranscriptRef)
		if key == "" && r.Annotations != nil {
			key = strings.TrimSpace(r.Annotations[faberv1beta1.AnnotationRunID])
		}
		if key == "" {
			key = r.Name
		}
		seen[key] = struct{}{}
	}

	if h.store != nil && dedupeKey != "" {
		records, err := h.store.ListRecentByDedupeKey(ctx, auto.Name, dedupeKey, 100)
		if err != nil {
			return 0, err
		}
		for _, rec := range records {
			if rec.Phase == string(faberv1beta1.RunPhaseSkipped) || rec.Phase == string(faberv1beta1.RunPhaseCancelled) {
				continue
			}
			key := strings.TrimSpace(rec.RunID)
			if key != "" {
				seen[key] = struct{}{}
			}
		}
	}

	return len(seen), nil
}

// enrichPRRunInput ensures PR metadata and command instructions are present on
// the run input JSON so Playbook routes and actions (review_pr, push_to_pr) can read them.
func enrichPRRunInput(inputMap map[string]any, prEv parsedPREvent) ([]byte, error) {
	if inputMap == nil {
		inputMap = map[string]any{}
	}
	if prEv.Number > 0 {
		if _, exists := inputMap["prNumber"]; !exists {
			inputMap["prNumber"] = prEv.Number
		}
	}
	if prEv.HeadSHA != "" {
		if _, exists := inputMap["headSHA"]; !exists {
			inputMap["headSHA"] = prEv.HeadSHA
		}
	}
	if prEv.HeadRef != "" {
		if _, exists := inputMap["headRef"]; !exists {
			inputMap["headRef"] = prEv.HeadRef
		}
		if _, exists := inputMap["branch"]; !exists {
			inputMap["branch"] = prEv.HeadRef
		}
	}
	if prEv.BaseRef != "" {
		if _, exists := inputMap["baseRef"]; !exists {
			inputMap["baseRef"] = prEv.BaseRef
		}
	}
	if prEv.Author != "" {
		if _, exists := inputMap["prAuthor"]; !exists {
			inputMap["prAuthor"] = prEv.Author
		}
	}
	if prEv.IsCommentCommand {
		inputMap["command"] = prEv.MatchedCommand
		inputMap["commandActor"] = prEv.Commenter
		inputMap["mode"] = prEv.mode()
		if prEv.mode() == "fix" {
			inputMap["requestedAction"] = string(faberv1beta1.ActionKindPushToPR)
		} else {
			inputMap["requestedAction"] = string(faberv1beta1.ActionKindReviewPR)
		}
	}
	if _, exists := inputMap["pr"]; !exists {
		inputMap["pr"] = prEv.toCELMap()
	}
	return json.Marshal(inputMap)
}
