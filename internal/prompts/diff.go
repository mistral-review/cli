package prompts

import (
	"fmt"
	"strings"
)

// maxDiffCells caps the LCS matrix of a line diff (linesA * linesB). Beyond
// it the diff degrades to an honest summary instead of burning unbounded
// memory or time on pathological inputs.
const maxDiffCells = 1_000_000

// diffOp is one line of a computed diff: kind is ' ' (context), '-' (removed
// from a) or '+' (added in b).
type diffOp struct {
	kind byte
	text string
}

// splitLines splits s into lines keeping their trailing newlines. A final
// line without a newline keeps no terminator.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if strings.HasSuffix(s, "\n") {
		// SplitAfter leaves a trailing empty element after the final newline.
		lines = lines[:len(lines)-1]
	}
	return lines
}

// diffLines computes the line diff between a and b with an LCS matrix.
// ok is false when the input exceeds maxDiffCells.
func diffLines(a, b []string) (ops []diffOp, ok bool) {
	n, m := len(a), len(b)
	if n*m > maxDiffCells {
		return nil, false
	}
	// lcs[i][j] = length of the LCS of a[i:] and b[j:].
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	ops = make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: ' ', text: a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			ops = append(ops, diffOp{kind: '-', text: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', text: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', text: b[j]})
	}
	return ops, true
}

// UnifiedDiff returns a unified-format diff between contents a and b with
// context lines of surrounding context. labels name the two sides in the
// header. When the inputs are too large for a detailed diff, it returns an
// honest summary line instead. Identical inputs produce an empty string.
func UnifiedDiff(a, b, labelA, labelB string, context int) string {
	if a == b {
		return ""
	}
	aLines := splitLines(a)
	bLines := splitLines(b)
	ops, ok := diffLines(aLines, bLines)
	if !ok {
		return fmt.Sprintf("--- %s\n+++ %s\n(detailed diff omitted: %d vs %d lines exceed the safe diff size; compare the recorded SHA256 values instead)\n", labelA, labelB, len(aLines), len(bLines))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", labelA, labelB)

	// Group ops into hunks: a hunk starts context lines before the first
	// change and ends context lines after the last change; hunks separated by
	// more than 2*context context lines stay distinct.
	type hunk struct{ start, end int } // op indices, end exclusive
	var hunks []hunk
	for idx, op := range ops {
		if op.kind == ' ' {
			continue
		}
		start := idx - context
		if start < 0 {
			start = 0
		}
		end := idx + context + 1
		if end > len(ops) {
			end = len(ops)
		}
		if len(hunks) > 0 && start <= hunks[len(hunks)-1].end {
			if end > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = end
			}
		} else {
			hunks = append(hunks, hunk{start: start, end: end})
		}
	}

	// Line numbers of each side at every op boundary.
	aNo, bNo := 1, 1
	aAt := make([]int, len(ops)+1)
	bAt := make([]int, len(ops)+1)
	for idx, op := range ops {
		aAt[idx], bAt[idx] = aNo, bNo
		switch op.kind {
		case ' ':
			aNo++
			bNo++
		case '-':
			aNo++
		case '+':
			bNo++
		}
	}
	aAt[len(ops)], bAt[len(ops)] = aNo, bNo

	for _, h := range hunks {
		aStart, bStart := aAt[h.start], bAt[h.start]
		aCount, bCount := 0, 0
		for _, op := range ops[h.start:h.end] {
			switch op.kind {
			case ' ':
				aCount++
				bCount++
			case '-':
				aCount++
			case '+':
				bCount++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)
		for _, op := range ops[h.start:h.end] {
			line := op.text
			terminated := strings.HasSuffix(line, "\n")
			if !terminated {
				line += "\n"
			}
			out.WriteByte(op.kind)
			out.WriteString(line)
			if !terminated {
				out.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	return out.String()
}
