package publisher

import (
	"regexp"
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
	fences := suggestionFenceRe.FindAllStringSubmatch(commentText(f), -1)
	switch len(fences) {
	case 0:
		return f.Line, f.Line, true
	case 1:
	default:
		return 0, 0, false
	}
	m := fences[0]
	if strings.TrimSpace(m[1]) == "" {
		return 0, 0, false
	}
	suggested := strings.Split(m[1], "\n")
	if looksLikeDiff(m[1]) || removesAndAdds(suggested) {
		return 0, 0, false
	}
	if len(suggested) == 1 {
		n := len(f.SourceBefore)
		if n == 0 || bracketDepth(f.SourceBefore[n-1:]) != bracketDepth(suggested) {
			return 0, 0, false
		}
		if strings.TrimSpace(suggested[0]) != "" && indent(f.SourceBefore[n-1]) != indent(suggested[0]) {
			return 0, 0, false
		}
		// "- x" or "+ x", indented or not, on a line that did not start that
		// way is a change written as diff.
		if marker := strings.TrimSpace(suggested[0]); (strings.HasPrefix(marker, "- ") || strings.HasPrefix(marker, "+ ")) &&
			!strings.HasPrefix(strings.TrimSpace(f.SourceBefore[n-1]), marker[:2]) {
			return 0, 0, false
		}
		if restatesWithSign(strings.TrimSpace(suggested[0]), strings.TrimSpace(f.SourceBefore[n-1])) {
			return 0, 0, false
		}
		// A header whose block is delimited by indentation leaves its body
		// behind when replaced by a line that opens no block.
		header := strings.TrimSpace(f.SourceBefore[n-1])
		if strings.HasSuffix(header, ":") && !strings.HasSuffix(strings.TrimSpace(suggested[0]), ":") &&
			len(f.SourceAfter) > 0 && len(indent(f.SourceAfter[0])) > len(indent(f.SourceBefore[n-1])) {
			return 0, 0, false
		}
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
	if start == 0 {
		return 0, 0, false
	}
	for line := first; line <= f.Line; line++ {
		if line != start && source[line] == strings.TrimSpace(suggested[0]) {
			return 0, 0, false
		}
	}
	for i, line := range suggested {
		if text, known := source[start+i]; known && restatesWithSign(strings.TrimSpace(line), text) {
			return 0, 0, false
		}
	}
	if indent(raw[start]) != indent(suggested[0]) {
		return 0, 0, false
	}
	if strings.HasPrefix(suggested[0], "- ") && !strings.HasPrefix(source[start], "- ") {
		return 0, 0, false
	}
	// Without brackets the depth check proves nothing, so only a line for
	// line replacement is trusted.
	bracketed := strings.ContainsAny(m[1], "{}[]()")
	balanced := func(line int) bool {
		if !bracketed && line-start+1 != len(suggested) {
			return false
		}
		replaced := make([]string, 0, line-start+1)
		for l := start; l <= line; l++ {
			replaced = append(replaced, source[l])
		}
		return bracketDepth(replaced) == bracketDepth(suggested)
	}
	last := strings.TrimSpace(suggested[len(suggested)-1])
	ends := 0
	for line := start + 1; line <= f.Line+len(f.SourceAfter); line++ {
		if source[line] == last && last != "" && balanced(line) {
			ends++
		}
	}
	// Two balanced ends mean adjacent blocks; either could be the target.
	if ends != 1 {
		return 0, 0, false
	}
	end = closestMatch(source, last, start+1, f.Line+len(f.SourceAfter), start+len(suggested)-1, balanced)
	if end == 0 || end < f.Line || !targetable(f, commentable, start, end) {
		return 0, 0, false
	}
	replaced := make([]string, 0, end-start+1)
	for l := start; l <= end; l++ {
		replaced = append(replaced, source[l])
	}
	if closers(replaced) > closers(suggested) {
		return 0, 0, false
	}
	inSuggestion := map[string]bool{}
	for _, line := range suggested {
		inSuggestion[strings.TrimSpace(line)] = true
	}
	for l := start + 1; l < end; l++ {
		if extendedCopy(source[l], last) && !inSuggestion[source[l]] {
			return 0, 0, false
		}
	}
	return start, end, true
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

// anchorInline is the line range a finding's inline comment goes on.
// placed is false when the finding has a suggestion whose replaced range is
// unknown; its rendered body must then go through demoteSuggestions.
func anchorInline(f payload.Finding, commentable map[int]bool) (startLine, line int, placed bool) {
	start, end, ok := suggestionRange(f, commentable)
	switch {
	case !ok:
		return 0, f.Line, false
	case start == end:
		return 0, end, true
	}
	return start, end, true
}

// demoteSuggestions turns the suggestion blocks of a rendered comment into
// plain code blocks (diff blocks when written as diff lines): the code still
// shows where the suggestion would, but cannot be committed onto the wrong
// lines.
// Only the info string changes unless the block is a whole empty fence, so
// the fences of the escaped body still pair the way they did.
func demoteSuggestions(body string) string {
	var b strings.Builder
	last := 0
	for _, m := range suggestionFenceRe.FindAllStringSubmatchIndex(body, -1) {
		b.WriteString(body[last:m[0]])
		last = m[1]
		code := ""
		if m[2] >= 0 {
			code = body[m[2]:m[3]]
		}
		rest := body[m[0]:m[1]]
		rest = rest[strings.IndexByte(rest, '\n')+1:]
		after := strings.TrimLeft(body[m[1]:], " \t")
		wholeFence := (m[0] == 0 || body[m[0]-1] == '\n') && (after == "" || after[0] == '\n')
		switch {
		case strings.TrimSpace(code) == "" && wholeFence:
			b.WriteString("*(suggests deleting the commented line)*")
		case strings.TrimSpace(code) != "" && looksLikeDiff(code):
			b.WriteString("```diff\n" + rest)
		default:
			b.WriteString("```\n" + rest)
		}
	}
	b.WriteString(body[last:])
	return b.String()
}

// looksLikeDiff reports whether a suggestion body was written as diff lines:
// every line prefixed by +, - or a space, and at least one by + or by a -
// not followed by a space (a markdown list alone is "- " and space).
// Committed, those prefixes would land in the file.
func looksLikeDiff(code string) bool {
	marked, dashSpace, oneSpaceContext := false, false, false
	for _, line := range strings.Split(strings.ReplaceAll(code, "\r\n", "\n"), "\n") {
		switch {
		case line == "":
		case line[0] == ' ':
			oneSpaceContext = oneSpaceContext || !strings.HasPrefix(line, "  ")
		case line[0] == '+':
			marked = true
		case line[0] == '-':
			if strings.HasPrefix(line, "- ") {
				dashSpace = true
			} else {
				marked = true
			}
		default:
			return false
		}
	}
	// A markdown list continues with two spaces; "- x" then " y" is a
	// deletion with a diff context line.
	return marked || dashSpace && oneSpaceContext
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

// closers counts the lines that start with a closing bracket and bring the
// running depth back to the block's final depth. A replaced region with more
// of them than the suggestion runs past the block the suggestion rewrites,
// which happens when the real closer carries trailing text ("} // done") and
// a later block's closer matched instead.
func closers(lines []string) int {
	target, depth, n := bracketDepth(lines), 0, 0
	for _, line := range lines {
		depth += bracketDepth([]string{line})
		if trimmed := strings.TrimSpace(line); trimmed != "" && strings.ContainsRune("}])", rune(trimmed[0])) && depth == target {
			n++
		}
	}
	return n
}

// extendedCopy reports whether line is want followed by more text, such as
// "} // done" or "} else {" for "}": a boundary the exact match on the
// suggestion's last line skipped on its way to a later copy.
func extendedCopy(line, want string) bool {
	return want != "" && strings.HasPrefix(line, want) && strings.TrimSpace(line[len(want):]) != ""
}

// removesAndAdds reports whether the body has both a line starting with "-"
// and one starting with "+", after indentation: a change written as diff.
func removesAndAdds(lines []string) bool {
	minus, plus := false, false
	for _, line := range lines {
		t := strings.TrimLeft(line, " \t")
		minus = minus || strings.HasPrefix(t, "-")
		plus = plus || strings.HasPrefix(t, "+")
	}
	return minus && plus
}

var identifierRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// restatesWithSign reports whether line is a "+" or "-" followed by source
// (exactly, or with the same identifiers in order) when source does not
// start with that sign itself: a diff marker on the line it changes, which a
// commit would write into the file.
func restatesWithSign(line, source string) bool {
	if line == "" || (line[0] != '-' && line[0] != '+') || strings.HasPrefix(source, line[:1]) {
		return false
	}
	rest := strings.TrimSpace(line[1:])
	if rest == "" || source == "" {
		return false
	}
	if rest == source {
		return true
	}
	a, b := identifierRe.FindAllString(rest, -1), identifierRe.FindAllString(source, -1)
	return len(a) > 0 && strings.Join(a, " ") == strings.Join(b, " ")
}

func indent(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}
