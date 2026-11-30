package domain

import "strings"

// The error tail of a failed sandboxed run (ENG-3252). A method or code run
// that exits with an error leaves its reason on standard error — for Python,
// the traceback ending in "ExceptionType: message". The run result keeps up
// to 64 KiB of it (SandboxedRunResult.Stderr); what a log line, a record or a
// refusal carries is this short tail: the last few lines, so the exception
// line is always in it, bounded so a run that floods its stderr cannot flood
// a log or a record. Live run R-20261130T124822Z-e1-rerun15 lost the reason
// of a crashed relevance screen because only "exit 1" was kept.

const (
	// errorTailLines and errorTailRunes bound a tail: a traceback's last
	// frames and its exception line fit; a flood does not.
	errorTailLines = 8
	errorTailRunes = 1200
)

// SandboxedErrorTail is the last lines of a run's standard error, blank lines
// dropped, joined by newlines and cut to the last errorTailRunes runes. "" when
// stderr holds nothing.
func SandboxedErrorTail(stderr string) string {
	var keep []string
	lines := strings.Split(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0 && len(keep) < errorTailLines; i-- {
		if s := strings.TrimRight(lines[i], " \t"); strings.TrimSpace(s) != "" {
			keep = append(keep, s)
		}
	}
	for i, j := 0, len(keep)-1; i < j; i, j = i+1, j-1 {
		keep[i], keep[j] = keep[j], keep[i]
	}
	out := strings.Join(keep, "\n")
	if r := []rune(out); len(r) > errorTailRunes {
		out = "…" + string(r[len(r)-errorTailRunes:])
	}
	return out
}

// SandboxedErrorLine is the last non-blank line of a run's standard error —
// for a Python failure, "ExceptionType: message" — cut to errorTailRunes. ""
// when stderr holds nothing.
func SandboxedErrorLine(stderr string) string {
	lines := strings.Split(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			if r := []rune(s); len(r) > errorTailRunes {
				s = string(r[:errorTailRunes]) + "…"
			}
			return s
		}
	}
	return ""
}
