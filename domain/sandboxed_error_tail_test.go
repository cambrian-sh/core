package domain

import (
	"strings"
	"testing"
)

func TestSandboxedErrorTail(t *testing.T) {
	tb := "Traceback (most recent call last):\n  File \"x.py\", line 3, in <module>\n    main()\n\n  File \"x.py\", line 2, in main\n" +
		"    raise ValueError(\"the outcome has no values\")\nValueError: the outcome has no values\r\n\n"
	if got := SandboxedErrorLine(tb); got != "ValueError: the outcome has no values" {
		t.Fatalf("line %q", got)
	}
	tail := SandboxedErrorTail(tb)
	if !strings.HasSuffix(tail, "ValueError: the outcome has no values") || strings.Contains(tail, "\n\n") || strings.Count(tail, "\n") > 7 {
		t.Fatalf("tail %q", tail)
	}
	flood := strings.Repeat("x", 5000) + "\nBoom: last"
	if got := SandboxedErrorTail(flood); len([]rune(got)) > 1201 || !strings.HasSuffix(got, "Boom: last") {
		t.Fatalf("bounded tail: %d runes", len([]rune(got)))
	}
	if SandboxedErrorTail("  \n ") != "" || SandboxedErrorLine("") != "" {
		t.Fatal("empty stderr has no tail")
	}
}
