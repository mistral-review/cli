package prompts

import (
	"strings"
	"testing"
)

func TestUnifiedDiff(t *testing.T) {
	t.Run("identical inputs produce empty output", func(t *testing.T) {
		if got := UnifiedDiff("a\nb\n", "a\nb\n", "a", "b", 3); got != "" {
			t.Errorf("identical diff = %q", got)
		}
	})

	t.Run("addition", func(t *testing.T) {
		got := UnifiedDiff("a\n", "a\nb\n", "old", "new", 3)
		for _, want := range []string{"--- old", "+++ new", "@@ -1,1 +1,2 @@", " a", "+b"} {
			if !strings.Contains(got, want) {
				t.Errorf("diff missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("removal and change with context", func(t *testing.T) {
		got := UnifiedDiff("one\ntwo\nthree\n", "one\n2\nthree\n", "old", "new", 1)
		if !strings.Contains(got, "-two") || !strings.Contains(got, "+2") {
			t.Errorf("change not shown:\n%s", got)
		}
		if !strings.Contains(got, " one") || !strings.Contains(got, " three") {
			t.Errorf("context lines missing:\n%s", got)
		}
	})

	t.Run("no trailing newline marker", func(t *testing.T) {
		got := UnifiedDiff("a", "b", "old", "new", 3)
		if !strings.Contains(got, "\\ No newline at end of file") {
			t.Errorf("missing no-newline marker:\n%s", got)
		}
	})

	t.Run("distant changes produce separate hunks", func(t *testing.T) {
		var a, b strings.Builder
		for i := 0; i < 20; i++ {
			a.WriteString("line\n")
			b.WriteString("line\n")
		}
		aLines := strings.Repeat("line\n", 20)
		bLines := "CHANGED\n" + strings.Repeat("line\n", 18) + "CHANGED\n"
		_ = a
		_ = b
		got := UnifiedDiff(aLines, bLines, "old", "new", 1)
		if strings.Count(got, "@@") != 4 { // two hunk headers, each with @@ ... @@
			t.Errorf("expected two hunks:\n%s", got)
		}
	})

	t.Run("oversize input degrades to an honest summary", func(t *testing.T) {
		big := strings.Repeat("x\n", 2000) // 2000 x 2000 = 4M cells > cap
		got := UnifiedDiff(big, big+"y\n", "old", "new", 3)
		if !strings.Contains(got, "detailed diff omitted") {
			t.Errorf("oversize diff did not degrade to summary:\n%.200s", got)
		}
	})
}

func TestSplitLines(t *testing.T) {
	lines := splitLines("a\nb\n")
	if len(lines) != 2 || lines[0] != "a\n" || lines[1] != "b\n" {
		t.Errorf("splitLines with trailing NL = %q", lines)
	}
	lines = splitLines("a\nb")
	if len(lines) != 2 || lines[1] != "b" {
		t.Errorf("splitLines without trailing NL = %q", lines)
	}
	if got := splitLines(""); len(got) != 0 {
		t.Errorf("splitLines empty = %q", got)
	}
}
