package spanflame

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

func NormalizeWeight(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "seconds", "sec", "wall", "ms":
		return "seconds", nil
	case "dollars", "usd", "cost":
		return "dollars", nil
	case "input", "input_tokens":
		return "input_tokens", nil
	case "output", "output_tokens":
		return "output_tokens", nil
	case "reasoning", "reasoning_tokens":
		return "reasoning_tokens", nil
	default:
		return "", fmt.Errorf("unknown weight %q (want seconds, dollars, input_tokens, output_tokens, or reasoning_tokens)", raw)
	}
}

func WriteFolded(w io.Writer, rep Report, weight string) error {
	metric, err := NormalizeWeight(weight)
	if err != nil {
		return err
	}
	totals := make(map[string]int64)
	multiGroup := len(rep.Groups) > 1
	for _, g := range rep.Groups {
		var prefix []string
		if multiGroup {
			prefix = []string{sanitizeFrame(g.Label)}
		}
		collectFoldedTree(g.Aggregate, metric, prefix, totals)
	}

	keys := make([]string, 0, len(totals))
	for k, v := range totals {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := fmt.Fprintf(w, "%s %d\n", k, totals[k]); err != nil {
			return err
		}
	}
	return nil
}

func collectFoldedTree(tree *TreeView, metric string, prefix []string, totals map[string]int64) {
	if tree == nil || len(tree.Nodes) == 0 {
		return
	}
	idxByID := make(map[string]int, len(tree.Nodes))
	for i, n := range tree.Nodes {
		idxByID[n.ID] = i
	}
	children := make(map[int][]int, len(tree.Nodes))
	rootIdx := 0
	for i, n := range tree.Nodes {
		if n.ParentID == "" {
			rootIdx = i
			continue
		}
		if pIdx, ok := idxByID[n.ParentID]; ok && pIdx != i {
			children[pIdx] = append(children[pIdx], i)
		}
	}

	var walk func(u int, stack []string)
	walk = func(u int, stack []string) {
		n := tree.Nodes[u]
		cur := make([]string, len(stack)+1)
		copy(cur, stack)
		cur[len(stack)] = foldedFrameName(n)

		w := nodeFoldedSelfWeight(n, tree.Nodes, children[u], metric)
		if w > 0 {
			totals[strings.Join(cur, ";")] += w
		}
		for _, c := range children[u] {
			walk(c, cur)
		}
	}
	walk(rootIdx, prefix)
}

func nodeFoldedSelfWeight(n Node, all []Node, childIdxs []int, metric string) int64 {
	switch metric {
	case "seconds":
		covered := childrenCoveredDuration(n.StartSec, n.EndSec, all, childIdxs)
		selfSec := max(0.0, n.DurationSec-covered)
		return int64(math.Round(selfSec * 1000))
	case "dollars":
		return int64(math.Round(n.SelfDollars * 1e6))
	case "input_tokens":
		return int64(math.Round(n.SelfInputTokens))
	case "output_tokens":
		return int64(math.Round(n.SelfOutputTokens))
	case "reasoning_tokens":
		return int64(math.Round(n.SelfReasoningTokens))
	default:
		return 0
	}
}

func childrenCoveredDuration(parentStart, parentEnd float64, all []Node, childIdxs []int) float64 {
	if len(childIdxs) == 0 || parentEnd <= parentStart {
		return 0
	}
	ivs := make([]timeInterval, 0, len(childIdxs))
	for _, ci := range childIdxs {
		s := max(parentStart, all[ci].StartSec)
		e := min(parentEnd, all[ci].EndSec)
		if e > s {
			ivs = append(ivs, timeInterval{start: s, end: e})
		}
	}
	if len(ivs) == 0 {
		return 0
	}
	sort.Slice(ivs, func(i, j int) bool {
		if ivs[i].start != ivs[j].start {
			return ivs[i].start < ivs[j].start
		}
		return ivs[i].end < ivs[j].end
	})
	total := 0.0
	curS, curE := ivs[0].start, ivs[0].end
	for _, iv := range ivs[1:] {
		if iv.start <= curE {
			if iv.end > curE {
				curE = iv.end
			}
		} else {
			total += curE - curS
			curS, curE = iv.start, iv.end
		}
	}
	total += curE - curS
	return total
}

func foldedFrameName(n Node) string {
	switch {
	case n.Depth == 0:
		if n.Stage != "" {
			return sanitizeFrame(n.Stage)
		}
		return "review_run"
	case n.Depth == 1 && n.Kind == "":
		label := strings.ReplaceAll(n.Label, " #", "#")
		if label != "" {
			return sanitizeFrame(label)
		}
		return sanitizeFrame(n.Stage)
	case n.Kind == "turn":
		return sanitizeFrame(strings.ReplaceAll(n.Label, " ", "-"))
	case n.Kind == "subagent_turn":
		return sanitizeFrame(strings.ReplaceAll(n.Label, " ", "-"))
	case n.Kind == "tool" || n.Kind == "subagent_tool":
		if n.ToolName != "" {
			return sanitizeFrame(n.ToolName)
		}
		return sanitizeFrame(n.Kind)
	default:
		if n.Label != "" {
			return sanitizeFrame(n.Label)
		}
		return sanitizeFrame(n.ID)
	}
}

func sanitizeFrame(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == ';', r == ' ', r == '\t', r == '\r', r == '\n':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
