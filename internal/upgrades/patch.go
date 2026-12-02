package upgrades

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// SpanEdit defines one deterministic byte-range replacement verified against OldText.
type SpanEdit struct {
	StartOffset int    `json:"startOffset"`
	EndOffset   int    `json:"endOffset"`
	OldText     string `json:"oldText"`
	NewText     string `json:"newText"`
}

// FilePatch holds the deterministic before/after content and edits for one file.
type FilePatch struct {
	File    string     `json:"file"`
	Edits   []SpanEdit `json:"edits"`
	Updated []byte     `json:"-"`
	Summary string     `json:"summary"`
}

// VersionChange describes a target version and/or digest update for a scanned Dependency.
type VersionChange struct {
	Dependency Dependency
	NewVersion string
	NewDigest  string
}

// ApplyPatch applies non-overlapping SpanEdits to original bytes in reverse offset order,
// preserving all surrounding formatting, indentation, quotes, and comments.
// It fails closed if any offset is out of range, overlaps another edit, or does not match OldText.
func ApplyPatch(original []byte, edits []SpanEdit) ([]byte, error) {
	if len(edits) == 0 {
		out := make([]byte, len(original))
		copy(out, original)
		return out, nil
	}

	sorted := make([]SpanEdit, len(edits))
	copy(sorted, edits)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartOffset != sorted[j].StartOffset {
			return sorted[i].StartOffset < sorted[j].StartOffset
		}
		return sorted[i].EndOffset < sorted[j].EndOffset
	})

	for i, ed := range sorted {
		if ed.StartOffset < 0 || ed.EndOffset < ed.StartOffset || ed.EndOffset > len(original) {
			return nil, fmt.Errorf("upgrades: edit %d span [%d:%d] out of range (len=%d)", i, ed.StartOffset, ed.EndOffset, len(original))
		}
		if i > 0 && ed.StartOffset < sorted[i-1].EndOffset {
			return nil, fmt.Errorf("upgrades: overlapping edits at [%d:%d] and [%d:%d]",
				sorted[i-1].StartOffset, sorted[i-1].EndOffset, ed.StartOffset, ed.EndOffset)
		}
		actual := string(original[ed.StartOffset:ed.EndOffset])
		if actual != ed.OldText {
			return nil, fmt.Errorf("upgrades: span [%d:%d] drift: found %q, expected %q", ed.StartOffset, ed.EndOffset, actual, ed.OldText)
		}
	}

	var buf bytes.Buffer
	buf.Grow(len(original))
	cursor := 0
	for _, ed := range sorted {
		buf.Write(original[cursor:ed.StartOffset])
		buf.WriteString(ed.NewText)
		cursor = ed.EndOffset
	}
	buf.Write(original[cursor:])
	return buf.Bytes(), nil
}

// EditsForChange computes the exact surgical SpanEdits required for one VersionChange,
// preserving GitHub Actions SHA pins + version comments and dual tag+digest image pins.
func EditsForChange(ch VersionChange) ([]SpanEdit, error) {
	dep := ch.Dependency
	newVer := strings.TrimSpace(ch.NewVersion)
	newDig := strings.TrimSpace(ch.NewDigest)

	var edits []SpanEdit
	if newVer != "" && newVer != dep.CurrentValue {
		if !dep.VersionSpan.Valid() {
			return nil, fmt.Errorf("upgrades: dependency %s (%s:%d) has invalid version span", dep.PackageName, dep.File, dep.Line)
		}
		edits = append(edits, SpanEdit{
			StartOffset: dep.VersionSpan.StartOffset,
			EndOffset:   dep.VersionSpan.EndOffset,
			OldText:     dep.VersionSpan.MatchText,
			NewText:     newVer,
		})
	}

	if newDig != "" && newDig != dep.CurrentDigest && dep.DigestSpan != nil {
		if !dep.DigestSpan.Valid() {
			return nil, fmt.Errorf("upgrades: dependency %s (%s:%d) has invalid digest span", dep.PackageName, dep.File, dep.Line)
		}
		// Avoid emitting a duplicate edit if VersionSpan and DigestSpan point to the exact same span.
		sameSpan := len(edits) > 0 &&
			edits[0].StartOffset == dep.DigestSpan.StartOffset &&
			edits[0].EndOffset == dep.DigestSpan.EndOffset
		if !sameSpan {
			edits = append(edits, SpanEdit{
				StartOffset: dep.DigestSpan.StartOffset,
				EndOffset:   dep.DigestSpan.EndOffset,
				OldText:     dep.DigestSpan.MatchText,
				NewText:     newDig,
			})
		}
	}
	return edits, nil
}

// BuildFilePatches groups VersionChanges by file, computes deterministic SpanEdits,
// applies them against files, and returns sorted FilePatch results.
func BuildFilePatches(files map[string][]byte, changes []VersionChange) ([]FilePatch, error) {
	byFile := make(map[string][]VersionChange)
	for _, ch := range changes {
		if ch.Dependency.File == "" {
			return nil, errors.New("upgrades: version change missing file path")
		}
		byFile[ch.Dependency.File] = append(byFile[ch.Dependency.File], ch)
	}

	filePaths := make([]string, 0, len(byFile))
	for p := range byFile {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	patches := make([]FilePatch, 0, len(filePaths))
	for _, path := range filePaths {
		orig, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("upgrades: source file %q not provided", path)
		}
		var allEdits []SpanEdit
		var parts []string
		for _, ch := range byFile[path] {
			eds, err := EditsForChange(ch)
			if err != nil {
				return nil, err
			}
			if len(eds) == 0 {
				continue
			}
			allEdits = append(allEdits, eds...)
			from := ch.Dependency.CurrentValue
			to := ch.NewVersion
			if to == "" || to == from {
				from = ch.Dependency.CurrentDigest
				to = ch.NewDigest
			}
			parts = append(parts, fmt.Sprintf("%s: %s -> %s", ch.Dependency.PackageName, from, to))
		}
		if len(allEdits) == 0 {
			continue
		}
		updated, err := ApplyPatch(orig, allEdits)
		if err != nil {
			return nil, fmt.Errorf("upgrades: patch %s: %w", path, err)
		}
		patches = append(patches, FilePatch{
			File:    path,
			Edits:   allEdits,
			Updated: updated,
			Summary: strings.Join(parts, ", "),
		})
	}
	return patches, nil
}
