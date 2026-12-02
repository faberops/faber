package runner

import (
	"fmt"
	"strings"

	"github.com/faberops/faber/internal/engine/llm"
)

const (
	// DefaultCompactionMaxMessages is the default message count threshold used
	// when CompactionConfig.Enabled is true and no explicit threshold is configured.
	DefaultCompactionMaxMessages = 36
	// DefaultCompactionMaxEstimatedTokens is the default estimated token threshold
	// used when CompactionConfig.Enabled is true and no explicit threshold is configured.
	DefaultCompactionMaxEstimatedTokens = 32000
	// DefaultCompactionKeepRecentTurns is the default number of recent conversation
	// turns preserved verbatim at the tail during a compaction batch.
	DefaultCompactionKeepRecentTurns = 6
	// DefaultCompactionMaxSummaryBytes bounds the deterministic summary message
	// produced by one compaction batch.
	DefaultCompactionMaxSummaryBytes = 6144

	compactionSummaryHeaderPrefix = "[compacted tool history:"
	maxToolSnippetBytes           = 180
	maxToolCallArgSnippetBytes    = 140
	maxAssistantSnippetBytes      = 140
)

// CompactionConfig configures batch compaction of older tool-result turns in
// Runner.Run. Compaction runs only in batches when message count or estimated
// token budget crosses the configured threshold so the prompt-cache prefix
// remains byte-for-byte stable between batches.
type CompactionConfig struct {
	// Enabled activates batch compaction when true. Defaults to false.
	Enabled bool
	// MaxMessages triggers one compaction batch when len(messages) exceeds this
	// value. Zero disables message-count triggering unless MaxEstimatedTokens is
	// also zero (in which case DefaultCompactionMaxMessages applies).
	MaxMessages int
	// MaxEstimatedTokens triggers one compaction batch when EstimateMessageTokens
	// exceeds this value. Zero disables token triggering unless MaxMessages is
	// also zero (in which case DefaultCompactionMaxEstimatedTokens applies).
	MaxEstimatedTokens int
	// KeepRecentTurns sets how many recent atomic turns stay untouched at the tail.
	// Defaults to DefaultCompactionKeepRecentTurns when <= 0.
	KeepRecentTurns int
	// MaxSummaryBytes caps the serialized UTF-8 byte length of the deterministic
	// compaction summary message. Defaults to DefaultCompactionMaxSummaryBytes when <= 0.
	MaxSummaryBytes int
}

// CompactionStats summarizes one batch compaction pass.
type CompactionStats struct {
	BeforeMessages        int
	AfterMessages         int
	BeforeEstimatedTokens int
	AfterEstimatedTokens  int
	CompactedTurns        int
	CompactedToolResults  int
}

type conversationTurn struct {
	messages       []llm.Message
	hasToolResults bool
	isSummary      bool
}

// EstimateMessageTokens returns a deterministic heuristic token estimate for
// messages (approximately 4 bytes per token plus fixed per-message framing overhead).
func EstimateMessageTokens(messages []llm.Message) int {
	total := 0
	for _, m := range messages {
		bytes := len(m.Content) + len(m.ReasoningContent) + len(m.ToolName) + len(m.ToolCallID)
		for _, tc := range m.ToolCalls {
			bytes += len(tc.ID) + len(tc.Name) + len(tc.Arguments)
		}
		// 4 bytes/token rounded up + 4 tokens framing per message.
		total += (bytes+3)/4 + 4
	}
	return total
}

// CompactMessages checks whether messages crosses cfg thresholds and, if so,
// compacts older tool-result turns in one deterministic batch while preserving:
//   - any leading RoleSystem messages and the initial RoleUser prompt untouched
//   - the system prompt and tool definitions prefix (external to messages) untouched
//   - the most recent KeepRecentTurns atomic turns untouched (never splitting an
//     assistant ToolCalls message from its paired RoleTool responses)
//
// When thresholds are not crossed (or no compactable older tool-result turns exist),
// messages is returned unmodified with didCompact == false to preserve prompt-cache
// prefix stability between batches.
func CompactMessages(messages []llm.Message, cfg CompactionConfig) ([]llm.Message, bool, CompactionStats) {
	beforeTokens := EstimateMessageTokens(messages)
	stats := CompactionStats{
		BeforeMessages:        len(messages),
		AfterMessages:         len(messages),
		BeforeEstimatedTokens: beforeTokens,
		AfterEstimatedTokens:  beforeTokens,
	}

	if !cfg.Enabled || len(messages) == 0 {
		return messages, false, stats
	}

	maxMsgs := cfg.MaxMessages
	maxTokens := cfg.MaxEstimatedTokens
	if maxMsgs <= 0 && maxTokens <= 0 {
		maxMsgs = DefaultCompactionMaxMessages
		maxTokens = DefaultCompactionMaxEstimatedTokens
	}

	msgTriggered := maxMsgs > 0 && len(messages) > maxMsgs
	tokTriggered := maxTokens > 0 && beforeTokens > maxTokens
	if !msgTriggered && !tokTriggered {
		return messages, false, stats
	}

	keepRecent := cfg.KeepRecentTurns
	if keepRecent <= 0 {
		keepRecent = DefaultCompactionKeepRecentTurns
	}
	maxSummaryBytes := cfg.MaxSummaryBytes
	if maxSummaryBytes <= 0 {
		maxSummaryBytes = DefaultCompactionMaxSummaryBytes
	}

	headEnd := pinnedHeadEnd(messages)
	tailTurns := groupConversationTurns(messages[headEnd:])
	if len(tailTurns) <= keepRecent {
		return messages, false, stats
	}

	splitIdx := len(tailTurns) - keepRecent
	candidates := tailTurns[:splitIdx]
	recent := tailTurns[splitIdx:]

	// Only compact when older turns actually contain tool results so non-tool
	// turns are never churned unnecessarily.
	hasToolTurn := false
	for _, ct := range candidates {
		if ct.hasToolResults {
			hasToolTurn = true
			break
		}
	}
	if !hasToolTurn {
		return messages, false, stats
	}

	summaryText, compactedTurns, compactedToolResults := buildCompactedSummary(candidates, maxSummaryBytes)
	summaryMsg := llm.Message{
		Role:    llm.RoleUser,
		Content: summaryText,
	}

	recentMsgCount := 0
	for _, rt := range recent {
		recentMsgCount += len(rt.messages)
	}

	compacted := make([]llm.Message, 0, headEnd+1+recentMsgCount)
	compacted = append(compacted, messages[:headEnd]...)
	compacted = append(compacted, summaryMsg)
	for _, rt := range recent {
		compacted = append(compacted, rt.messages...)
	}

	afterTokens := EstimateMessageTokens(compacted)
	stats.AfterMessages = len(compacted)
	stats.AfterEstimatedTokens = afterTokens
	stats.CompactedTurns = compactedTurns
	stats.CompactedToolResults = compactedToolResults
	return compacted, true, stats
}

// pinnedHeadEnd returns the index immediately after any leading RoleSystem
// messages and the initial RoleUser task message.
func pinnedHeadEnd(messages []llm.Message) int {
	i := 0
	for i < len(messages) && messages[i].Role == llm.RoleSystem {
		i++
	}
	if i < len(messages) && messages[i].Role == llm.RoleUser {
		i++
	}
	return i
}

// groupConversationTurns groups messages into atomic turns so an assistant
// message containing ToolCalls is always grouped with its immediately following
// paired RoleTool responses.
func groupConversationTurns(messages []llm.Message) []conversationTurn {
	var turns []conversationTurn
	for i := 0; i < len(messages); {
		msg := messages[i]
		if msg.Role == llm.RoleAssistant && len(msg.ToolCalls) > 0 {
			j := i + 1
			hasTool := false
			for j < len(messages) && messages[j].Role == llm.RoleTool {
				hasTool = true
				j++
			}
			turns = append(turns, conversationTurn{
				messages:       messages[i:j],
				hasToolResults: hasTool,
			})
			i = j
			continue
		}
		isSummary := msg.Role == llm.RoleUser && strings.HasPrefix(msg.Content, compactionSummaryHeaderPrefix)
		turns = append(turns, conversationTurn{
			messages:       messages[i : i+1],
			hasToolResults: msg.Role == llm.RoleTool,
			isSummary:      isSummary,
		})
		i++
	}
	return turns
}

func buildCompactedSummary(candidates []conversationTurn, maxSummaryBytes int) (string, int, int) {
	var lines []string
	compactedTurns := 0
	compactedToolResults := 0

	for _, turn := range candidates {
		if turn.isSummary && len(turn.messages) == 1 {
			// Carry forward prior compacted bullet lines deterministically.
			prevLines := strings.Split(turn.messages[0].Content, "\n")
			for _, ln := range prevLines {
				trimmed := strings.TrimSpace(ln)
				if strings.HasPrefix(trimmed, "- ") {
					lines = append(lines, trimmed)
				}
			}
			continue
		}

		compactedTurns++
		for _, m := range turn.messages {
			switch m.Role {
			case llm.RoleAssistant:
				if note := singleLineSnippet(m.Content, maxAssistantSnippetBytes); note != "" {
					lines = append(lines, fmt.Sprintf("- assistant: %s", note))
				}
				for _, tc := range m.ToolCalls {
					callName := strings.TrimSpace(tc.Name)
					if callName == "" {
						continue
					}
					argSnippet := singleLineSnippet(string(tc.Arguments), maxToolCallArgSnippetBytes)
					if argSnippet != "" {
						lines = append(lines, fmt.Sprintf("- call %s: %s", callName, argSnippet))
					} else {
						lines = append(lines, fmt.Sprintf("- call %s", callName))
					}
				}
			case llm.RoleTool:
				compactedToolResults++
				toolName := strings.TrimSpace(m.ToolName)
				if toolName == "" {
					toolName = "tool"
				}
				snippet := singleLineSnippet(m.Content, maxToolSnippetBytes)
				lines = append(lines, fmt.Sprintf("- tool %s (%d bytes): %s", toolName, len(m.Content), snippet))
			case llm.RoleUser:
				if note := singleLineSnippet(m.Content, maxAssistantSnippetBytes); note != "" {
					lines = append(lines, fmt.Sprintf("- user: %s", note))
				}
			}
		}
	}

	header := fmt.Sprintf("%s %d turns, %d tool results]\n", compactionSummaryHeaderPrefix, compactedTurns, compactedToolResults)
	var b strings.Builder
	b.WriteString(header)
	for _, ln := range lines {
		b.WriteString(ln)
		b.WriteByte('\n')
	}

	out := strings.TrimRight(b.String(), "\n")
	if len(out) <= maxSummaryBytes {
		return out, compactedTurns, compactedToolResults
	}

	trailer := "\n[summary bounded]"
	if maxSummaryBytes <= len(trailer) {
		return sliceUTF8Prefix(out, maxSummaryBytes), compactedTurns, compactedToolResults
	}
	return sliceUTF8Prefix(out, maxSummaryBytes-len(trailer)) + trailer, compactedTurns, compactedToolResults
}

func singleLineSnippet(raw string, maxBytes int) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if len(collapsed) <= maxBytes {
		return collapsed
	}
	return sliceUTF8Prefix(collapsed, maxBytes)
}
