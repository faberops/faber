package cli

import (
	"io"
	"os"
	"strings"
)

// CheckLevel is the outcome of one status or doctor check.
type CheckLevel string

// Check levels in increasing severity, SKIP marks checks that could not run.
const (
	LevelOK   CheckLevel = "ok"
	LevelSkip CheckLevel = "skip"
	LevelWarn CheckLevel = "warn"
	LevelFail CheckLevel = "fail"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiBlue   = "\x1b[34m"
)

// palette colors terminal output only when stdout is a TTY, NO_COLOR is unset
// (https://no-color.org) and TERM is not dumb.
type palette struct {
	on bool
}

func newPalette(w io.Writer, lookup func(string) (string, bool)) palette {
	if v, ok := lookup("NO_COLOR"); ok && v != "" {
		return palette{}
	}
	if term, ok := lookup("TERM"); ok && term == "dumb" {
		return palette{}
	}
	f, ok := w.(*os.File)
	if !ok {
		return palette{}
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return palette{}
	}
	return palette{on: true}
}

func (p palette) wrap(code, s string) string {
	if !p.on || s == "" {
		return s
	}
	return code + s + ansiReset
}

func (p palette) bold(s string) string  { return p.wrap(ansiBold, s) }
func (p palette) dim(s string) string   { return p.wrap(ansiDim, s) }
func (p palette) green(s string) string { return p.wrap(ansiGreen, s) }
func (p palette) amber(s string) string { return p.wrap(ansiYellow, s) }
func (p palette) red(s string) string   { return p.wrap(ansiRed, s) }
func (p palette) blue(s string) string  { return p.wrap(ansiBlue, s) }

// level renders a fixed-width level word so columns stay aligned with and
// without color.
func (p palette) level(l CheckLevel) string {
	word := strings.ToUpper(string(l))
	padded := word + strings.Repeat(" ", 4-len(word))
	switch l {
	case LevelOK:
		return p.green(padded)
	case LevelWarn:
		return p.amber(padded)
	case LevelFail:
		return p.red(padded)
	default:
		return p.dim(padded)
	}
}

func worstLevel(levels ...CheckLevel) CheckLevel {
	rank := map[CheckLevel]int{LevelOK: 0, LevelSkip: 1, LevelWarn: 2, LevelFail: 3}
	worst := LevelOK
	for _, l := range levels {
		if rank[l] > rank[worst] {
			worst = l
		}
	}
	return worst
}
