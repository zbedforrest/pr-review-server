package publisher

import (
	"strings"

	"pr-review-server/pkg/reviewer/payload"
)

// suggestionRange is the line range a finding's suggestion block replaces.
// GitHub applies a suggestion to exactly the lines its comment is anchored
// to, so a multi-line block posted on one line corrupts the file when
// committed. ok is false when the range cannot be found in the finding's
// source window or leaves the lines a review comment may target
// (commentable, or the finding's diff hunk when that is nil).
func suggestionRange(f payload.Finding, commentable map[int]bool) (start, end int, ok bool) {
	m := suggestionFenceRe.FindStringSubmatch(commentText(f))
	if m == nil {
		return f.Line, f.Line, true
	}
	suggested := strings.Split(m[1], "\n")
	if looksLikeDiff(m[1]) {
		return 0, 0, false
	}
	if len(suggested) == 1 {
		return f.Line, f.Line, true
	}
	if len(f.SourceBefore) == 0 {
		return 0, 0, false
	}
	source, raw := map[int]string{}, map[int]string{}
	first := f.Line - len(f.SourceBefore) + 1
	for i, text := range append(append([]string{}, f.SourceBefore...), f.SourceAfter...) {
		raw[first+i] = text
		source[first+i] = strings.TrimSpace(text)
	}

	start = closestMatch(source, strings.TrimSpace(suggested[0]), f.Line-len(suggested)+1, f.Line, f.Line, nil)
	// An edited first line is only trusted when the block is replaced line
	// for line, so the size pins the end.
	edited := start == 0
	if edited {
		start = f.Line
	}
	if indent(raw[start]) != indent(suggested[0]) {
		return 0, 0, false
	}
	balanced := func(line int) bool {
		if edited && line-start+1 != len(suggested) {
			return false
		}
		replaced := make([]string, 0, line-start+1)
		for l := start; l <= line; l++ {
			replaced = append(replaced, source[l])
		}
		return bracketDepth(replaced) == bracketDepth(suggested)
	}
	end = closestMatch(source, strings.TrimSpace(suggested[len(suggested)-1]), max(start, f.Line), f.Line+len(f.SourceAfter), start+len(suggested)-1, balanced)
	if end == 0 && insertsAfter(source, start, suggested) {
		end = start
	}
	if end == 0 || !targetable(f, commentable, start, end) {
		return 0, 0, false
	}
	return start, end, true
}

// insertsAfter reports whether the suggestion keeps line start and only adds
// lines after it, so replacing that one line applies it.
func insertsAfter(source map[int]string, start int, suggested []string) bool {
	if source[start] != strings.TrimSpace(suggested[0]) {
		return false
	}
	existing := map[string]bool{}
	for line, text := range source {
		if line > start && text != "" {
			existing[text] = true
		}
	}
	for _, added := range suggested[1:] {
		if existing[strings.TrimSpace(added)] {
			return false
		}
	}
	return true
}

// targetable reports whether every line in [start, end] can carry a review
// comment, so GitHub accepts the range as one multi-line anchor.
func targetable(f payload.Finding, commentable map[int]bool, start, end int) bool {
	if commentable == nil {
		hunkStart, hunkCount, ok := payload.HunkNewRange(f.DiffHunk)
		return ok && start >= hunkStart && end < hunkStart+hunkCount
	}
	for line := start; line <= end; line++ {
		if !commentable[line] {
			return false
		}
	}
	return true
}

// closestMatch is the line in [lo, hi] whose trimmed text equals want and
// that accept allows, nearest to target (the earlier line on a tie), or 0
// when none does.
func closestMatch(source map[int]string, want string, lo, hi, target int, accept func(int) bool) int {
	if want == "" {
		return 0
	}
	best := 0
	for line := lo; line <= hi; line++ {
		if text, known := source[line]; !known || text != want || (accept != nil && !accept(line)) {
			continue
		}
		if best == 0 || distance(line, target) < distance(best, target) {
			best = line
		}
	}
	return best
}

func distance(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

// anchorInline is where a finding's inline comment goes and the finding as it
// should render there. A suggestion whose replaced range is unknown is posted
// as a plain code block: the code still shows but cannot be committed onto
// the wrong lines.
func anchorInline(f payload.Finding, commentable map[int]bool) (startLine, line int, posted payload.Finding) {
	start, end, ok := suggestionRange(f, commentable)
	if !ok {
		f.Comment = suggestionFenceRe.ReplaceAllStringFunc(f.Comment, func(fence string) string {
			code := suggestionFenceRe.FindStringSubmatch(fence)[1]
			if looksLikeDiff(code) {
				return "```diff\n" + code + "\n```"
			}
			return "```\n" + code + "\n```"
		})
		return 0, f.Line, f
	}
	if start == end {
		return 0, end, f
	}
	return start, end, f
}

// looksLikeDiff reports whether a suggestion body was written as diff lines
// (every line prefixed by +, - or a space, at least one by +; a markdown
// list alone is "-" and space). Committed, those prefixes would land in the
// file.
func looksLikeDiff(code string) bool {
	added := false
	for _, line := range strings.Split(code, "\n") {
		switch {
		case line == "" || line[0] == '-' || line[0] == ' ':
		case line[0] == '+':
			added = true
		default:
			return false
		}
	}
	return added
}

// bracketDepth is the net count of opening over closing brackets in lines.
// A replaced block must match its suggestion's, or the commit would leave a
// closer behind or eat one, which a matching last line like "}" cannot rule
// out on its own.
func bracketDepth(lines []string) int {
	depth := 0
	for _, line := range lines {
		for _, r := range line {
			switch r {
			case '{', '[', '(':
				depth++
			case '}', ']', ')':
				depth--
			}
		}
	}
	return depth
}

func indent(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}
