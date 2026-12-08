package sandbox

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

const (
	unifiedContextLines = 3
	maxLCSMatrixCells   = 4_000_000
)

type diffOpKind uint8

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind diffOpKind
	line string
}

// DiffEditedFiles builds a DiffResult for files edited outside a sandbox.
// base holds the original content of each file and edited the new content.
// Files missing from base are reported as new. Unchanged files are skipped.
func DiffEditedFiles(base, edited map[string][]byte) *DiffResult {
	paths := make([]string, 0, len(edited))
	for p := range edited {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	out := &DiffResult{}
	var unified strings.Builder
	for _, p := range paths {
		oldContent, existed := base[p]
		content := edited[p]
		if existed && bytes.Equal(oldContent, content) {
			continue
		}
		out.Additions = append(out.Additions, FileChange{
			Path:       p,
			Content:    content,
			OldContent: oldContent,
			IsNew:      !existed,
		})
		unified.WriteString(formatUnifiedDiff(p, oldContent, content, !existed))
	}
	out.UnifiedDiff = unified.String()
	out.ChangedFiles = len(out.Additions)
	out.ChangedLines = countUnifiedDiffLines(out.UnifiedDiff)
	return out
}

func formatNewFileUnifiedDiff(relPath string, content []byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", relPath, relPath, relPath)
	if len(content) == 0 {
		return b.String()
	}
	lines := splitLines(content)
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, l := range lines {
		b.WriteByte('+')
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func formatDeletedFileUnifiedDiff(relPath string, oldContent []byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\ndeleted file mode 100644\n--- a/%s\n+++ /dev/null\n", relPath, relPath, relPath)
	if len(oldContent) == 0 {
		return b.String()
	}
	lines := splitLines(oldContent)
	fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(lines))
	for _, l := range lines {
		b.WriteByte('-')
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// formatUnifiedDiff computes an operator-side unified diff directly between
// oldContent and newContent without consulting sandbox-controlled git state.
func formatUnifiedDiff(relPath string, oldContent, newContent []byte, isNew bool) string {
	if isNew {
		return formatNewFileUnifiedDiff(relPath, newContent)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", relPath, relPath, relPath, relPath)

	oldLines := splitLines(oldContent)
	newLines := splitLines(newContent)

	if len(oldLines) == 0 && len(newLines) == 0 {
		return b.String()
	}

	ops := computeLineDiffOps(oldLines, newLines)

	hasChange := false
	for _, op := range ops {
		if op.kind != diffEqual {
			hasChange = true
			break
		}
	}
	if !hasChange {
		// Content bytes differed only in trailing newline presence.
		if len(oldLines) > 0 {
			last := oldLines[len(oldLines)-1]
			lineNum := len(oldLines)
			fmt.Fprintf(&b, "@@ -%d,1 +%d,1 @@\n", lineNum, lineNum)
			b.WriteByte('-')
			b.WriteString(last)
			b.WriteByte('\n')
			if len(oldContent) > 0 && oldContent[len(oldContent)-1] != '\n' {
				b.WriteString("\\ No newline at end of file\n")
			}
			b.WriteByte('+')
			b.WriteString(last)
			b.WriteByte('\n')
			if len(newContent) > 0 && newContent[len(newContent)-1] != '\n' {
				b.WriteString("\\ No newline at end of file\n")
			}
		}
		return b.String()
	}

	writeUnifiedHunks(&b, ops, unifiedContextLines)
	return b.String()
}

func computeLineDiffOps(oldLines, newLines []string) []diffOp {
	minLen := min(len(oldLines), len(newLines))
	prefix := 0
	for prefix < minLen && oldLines[prefix] == newLines[prefix] {
		prefix++
	}

	suffix := 0
	for suffix < minLen-prefix && oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	oldMid := oldLines[prefix : len(oldLines)-suffix]
	newMid := newLines[prefix : len(newLines)-suffix]

	ops := make([]diffOp, 0, len(oldLines)+len(newLines))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: diffEqual, line: oldLines[i]})
	}

	switch {
	case len(oldMid) == 0:
		for _, l := range newMid {
			ops = append(ops, diffOp{kind: diffInsert, line: l})
		}
	case len(newMid) == 0:
		for _, l := range oldMid {
			ops = append(ops, diffOp{kind: diffDelete, line: l})
		}
	case len(oldMid)*len(newMid) <= maxLCSMatrixCells:
		ops = append(ops, lcsDiffOps(oldMid, newMid)...)
	default:
		for _, l := range oldMid {
			ops = append(ops, diffOp{kind: diffDelete, line: l})
		}
		for _, l := range newMid {
			ops = append(ops, diffOp{kind: diffInsert, line: l})
		}
	}

	for i := len(oldLines) - suffix; i < len(oldLines); i++ {
		ops = append(ops, diffOp{kind: diffEqual, line: oldLines[i]})
	}
	return ops
}

func lcsDiffOps(oldMid, newMid []string) []diffOp {
	m := len(oldMid)
	n := len(newMid)
	cols := n + 1
	dp := make([]int32, (m+1)*cols)

	for i := m - 1; i >= 0; i-- {
		rowOffset := i * cols
		nextRowOffset := (i + 1) * cols
		for j := n - 1; j >= 0; j-- {
			switch {
			case oldMid[i] == newMid[j]:
				dp[rowOffset+j] = dp[nextRowOffset+j+1] + 1
			case dp[nextRowOffset+j] >= dp[rowOffset+j+1]:
				dp[rowOffset+j] = dp[nextRowOffset+j]
			default:
				dp[rowOffset+j] = dp[rowOffset+j+1]
			}
		}
	}

	ops := make([]diffOp, 0, m+n)
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case oldMid[i] == newMid[j]:
			ops = append(ops, diffOp{kind: diffEqual, line: oldMid[i]})
			i++
			j++
		case dp[(i+1)*cols+j] >= dp[i*cols+j+1]:
			ops = append(ops, diffOp{kind: diffDelete, line: oldMid[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: diffInsert, line: newMid[j]})
			j++
		}
	}
	for i < m {
		ops = append(ops, diffOp{kind: diffDelete, line: oldMid[i]})
		i++
	}
	for j < n {
		ops = append(ops, diffOp{kind: diffInsert, line: newMid[j]})
		j++
	}
	return ops
}

func writeUnifiedHunks(b *strings.Builder, ops []diffOp, contextLines int) {
	// Precompute 1-based line numbers before each op.
	oldPos := make([]int, len(ops)+1)
	newPos := make([]int, len(ops)+1)
	oLine, nLine := 1, 1
	for i, op := range ops {
		oldPos[i] = oLine
		newPos[i] = nLine
		switch op.kind {
		case diffEqual:
			oLine++
			nLine++
		case diffDelete:
			oLine++
		case diffInsert:
			nLine++
		}
	}
	oldPos[len(ops)] = oLine
	newPos[len(ops)] = nLine

	type hunkRange struct {
		start int
		end   int
	}
	var ranges []hunkRange
	for i, op := range ops {
		if op.kind == diffEqual {
			continue
		}
		if len(ranges) == 0 || i-ranges[len(ranges)-1].end > 2*contextLines+1 {
			ranges = append(ranges, hunkRange{start: i, end: i})
		} else {
			ranges[len(ranges)-1].end = i
		}
	}

	for _, r := range ranges {
		hStart := max(0, r.start-contextLines)
		hEnd := min(len(ops), r.end+1+contextLines)

		oldCount := 0
		newCount := 0
		for i := hStart; i < hEnd; i++ {
			switch ops[i].kind {
			case diffEqual:
				oldCount++
				newCount++
			case diffDelete:
				oldCount++
			case diffInsert:
				newCount++
			}
		}

		oldStart := oldPos[hStart]
		if oldCount == 0 && oldStart > 0 {
			oldStart--
		}
		newStart := newPos[hStart]
		if newCount == 0 && newStart > 0 {
			newStart--
		}

		fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := hStart; i < hEnd; i++ {
			switch ops[i].kind {
			case diffEqual:
				b.WriteByte(' ')
			case diffDelete:
				b.WriteByte('-')
			case diffInsert:
				b.WriteByte('+')
			}
			b.WriteString(ops[i].line)
			b.WriteByte('\n')
		}
	}
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func countUnifiedDiffLines(diff string) int {
	count := 0
	for _, line := range strings.Split(diff, "\n") {
		if len(line) == 0 {
			continue
		}
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if line[0] == '+' || line[0] == '-' {
			count++
		}
	}
	return count
}
