package changes

import "strings"

// Op is one line of a diff.
type Op struct {
	Kind string `json:"k"` // " " same, "+" added, "-" removed
	Text string `json:"t"`
	Old  int    `json:"o,omitempty"` // 1-based line in the old file (same/removed)
	New  int    `json:"n,omitempty"` // 1-based line in the new file (same/added)
}

// maxCells bounds the LCS table (int32 per cell) to keep a diff under
// ~16 MiB of memory; larger inputs get counts only.
const maxCells = 4 << 20

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// LineDiff returns the edit script from a to b, or ok=false when the inputs
// are too large to diff exactly (use Count instead).
func LineDiff(a, b []string) (ops []Op, ok bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	n, m := len(ma), len(mb)
	if int64(n+1)*int64(m+1) > maxCells {
		return nil, false
	}
	// lcs[i][j] = LCS length of ma[i:], mb[j:].
	w := m + 1
	lcs := make([]int32, (n+1)*w)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if ma[i] == mb[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else {
				lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
			}
		}
	}
	ops = make([]Op, 0, len(a)+m)
	oldLn, newLn := 1, 1
	same := func(t string) { ops = append(ops, Op{" ", t, oldLn, newLn}); oldLn++; newLn++ }
	for i := 0; i < pre; i++ {
		same(a[i])
	}
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && ma[i] == mb[j]:
			same(ma[i])
			i++
			j++
		case j < m && (i == n || lcs[i*w+j+1] >= lcs[(i+1)*w+j]):
			ops = append(ops, Op{Kind: "+", Text: mb[j], New: newLn})
			newLn++
			j++
		default:
			ops = append(ops, Op{Kind: "-", Text: ma[i], Old: oldLn})
			oldLn++
			i++
		}
	}
	for k := len(a) - suf; k < len(a); k++ {
		same(a[k])
	}
	return ops, true
}

// Count returns lines added and removed. It is exact when the diff fits in
// memory and otherwise a multiset approximation.
func Count(a, b []string) (added, removed int) {
	if ops, ok := LineDiff(a, b); ok {
		for _, o := range ops {
			switch o.Kind {
			case "+":
				added++
			case "-":
				removed++
			}
		}
		return
	}
	seen := make(map[string]int, len(a))
	for _, l := range a {
		seen[l]++
	}
	for _, l := range b {
		if seen[l] > 0 {
			seen[l]--
		} else {
			added++
		}
	}
	for _, c := range seen {
		removed += c
	}
	return
}

// Hunks keeps only changed lines plus ctx lines of context around them,
// marking gaps with a "@" op.
func Hunks(ops []Op, ctx int) []Op {
	keep := make([]bool, len(ops))
	for i, o := range ops {
		if o.Kind != " " {
			for k := max(0, i-ctx); k <= min(len(ops)-1, i+ctx); k++ {
				keep[k] = true
			}
		}
	}
	var out []Op
	gap := false
	for i, o := range ops {
		if !keep[i] {
			gap = true
			continue
		}
		if gap {
			out = append(out, Op{Kind: "@", Old: o.Old, New: o.New})
		}
		gap = false
		out = append(out, o)
	}
	return out
}
