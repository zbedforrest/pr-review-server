package publisher

import (
	"html"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// zeroWidthSpace splits a construct where an entity would show literally if
// the text turns out to be code.
const zeroWidthSpace = "\u200b"

// EscapeProseHTML neutralises agent prose the bot posts so that it fetches
// nothing, links nowhere it does not show, notifies nobody and gives no
// other bot a command. It is for text the caller may put on a line after
// text of its own or follow with more on the same line, so it trusts no
// construct that spans lines: every fence and every code span is escaped on
// the assumption that it may be prose, and a wrong guess about code shows a
// stray entity or invisible break inside code, never live markup.
func EscapeProseHTML(text string) string {
	if !RenderHygieneEnabled() {
		return text
	}
	var b strings.Builder
	for _, line := range strings.SplitAfter(normalizeLineEnds(text), "\n") {
		body := strings.TrimSuffix(line, "\n")
		b.WriteString(neutralizeLine(body, false) + line[len(body):])
	}
	out := b.String()
	// A caller's "[" right after would open an image.
	if strings.HasSuffix(out, "!") {
		out = strings.TrimSuffix(out, "!") + "&#33;"
	}
	return out
}

// escapeProseBlock is EscapeProseHTML for text the caller starts on a line
// of its own at the top level. A fenced block opened at column 0 is kept as
// written, one opened under a list or quote marker or indented is moved to
// column 0 inside a fence nothing in it can close, and an inline code span
// is kept as written where CommonMark cannot read it as anything but code
// (see trustSpan). Output that ends in a fence ends with a newline, so text
// appended after it starts a line of its own.
func escapeProseBlock(text string) string {
	if !RenderHygieneEnabled() {
		return text
	}
	var b strings.Builder
	fence := ""
	var lifted *liftedFence
	for _, line := range strings.SplitAfter(normalizeLineEnds(text), "\n") {
		body := strings.TrimSuffix(line, "\n")
		if line == "" {
			continue
		}
		if fence != "" {
			b.WriteString(body + "\n")
			if closesFence(body, fence) {
				fence = ""
			}
			continue
		}
		if lifted != nil {
			done, consumed := lifted.take(body)
			if !done {
				continue
			}
			b.WriteString(lifted.String())
			lifted = nil
			if consumed {
				continue
			}
		}
		if run := fenceOpening(body); run != "" {
			fence = run
			b.WriteString(body + "\n")
			continue
		}
		if lifted = liftOpening(body); lifted != nil {
			continue
		}
		b.WriteString(neutralizeLine(body, true) + line[len(body):])
	}
	if lifted != nil {
		b.WriteString(lifted.String())
	}
	if fence != "" {
		// Closed here so that text the caller appends is not read as code
		// and a later fence of its own does not close this one.
		b.WriteString(fence + "\n")
	}
	return b.String()
}

// lineEnds maps what some CommonMark renderer may read as a line ending to
// "\n", and other control characters renderers disagree on to what
// CommonMark makes of them, so the output means one thing everywhere.
var lineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n", "\u0085", "\n", "\v", " ", "\f", " ", "\x00", "\ufffd")

func normalizeLineEnds(text string) string {
	return lineEnds.Replace(text)
}

// fenceOpening returns the delimiter run when a line opens a fenced block at
// its very start, the one place no container can claim it.
func fenceOpening(line string) string {
	run := fenceRun(line)
	if len(run) < 3 {
		return ""
	}
	return run
}

// fenceRun is the leading run of backticks or tildes that could open a
// fence, empty when there is none or the info string holds a backtick.
func fenceRun(s string) string {
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return ""
	}
	n := 0
	for n < len(s) && s[n] == s[0] {
		n++
	}
	if n < 3 || (s[0] == '`' && strings.Contains(s[n:], "`")) {
		return ""
	}
	return s[:n]
}

// closesFence reports whether a line closes the fence: up to three spaces,
// a run of the fence's character at least as long, then only blanks.
func closesFence(line, fence string) bool {
	run := strings.TrimLeft(line, " ")
	if len(line)-len(run) > 3 {
		return false
	}
	run = strings.TrimRight(run, " \t")
	return len(run) >= len(fence) && strings.Trim(run, fence[:1]) == ""
}

// liftedFence is a fenced block opened after a list or quote marker or
// indentation, re-emitted at column 0 with its lines dedented.
type liftedFence struct {
	run, info string
	quotes    int
	width     int
	list      bool
	lines     []string
}

// liftOpening starts a liftedFence when the line opens a fence after a
// container prefix. A suggestion fence loses its info string: only one the
// author of the text wrote at column 0 may be applied as a suggestion.
func liftOpening(line string) *liftedFence {
	start := containerPrefix(line)
	if start == 0 {
		return nil
	}
	run := fenceRun(line[start:])
	if len(run) < 3 {
		return nil
	}
	prefix := line[:start]
	l := &liftedFence{run: run, quotes: strings.Count(prefix, ">")}
	if i := strings.LastIndexByte(prefix, '>'); i >= 0 {
		prefix = strings.TrimPrefix(prefix[i+1:], " ")
	}
	l.width = columns(prefix)
	l.list = strings.TrimLeft(prefix, " \t") != ""
	if info := strings.Fields(line[start+len(run):]); len(info) > 0 && fenceInfoRe.MatchString(info[0]) && !strings.HasPrefix(strings.ToLower(info[0]), "suggestion") {
		l.info = info[0]
	}
	return l
}

var fenceInfoRe = regexp.MustCompile(`^[A-Za-z0-9_+.#-]+$`)

// take adds a line to the block. done says the block ends at this line, and
// consumed that the line was its closing fence rather than text after it.
func (l *liftedFence) take(line string) (done, consumed bool) {
	for k := 0; k < l.quotes; k++ {
		rest := strings.TrimLeft(line, " ")
		if len(line)-len(rest) > 3 || rest == "" || rest[0] != '>' {
			return true, false
		}
		line = strings.TrimPrefix(rest[1:], " ")
	}
	trimmed := strings.TrimSpace(line)
	if l.list && trimmed != "" && indentWidth(line) < l.width {
		return true, false
	}
	if trimmed != "" && len(trimmed) >= len(l.run) && strings.Trim(trimmed, l.run[:1]) == "" && indentWidth(line) <= l.width+3 {
		return true, true
	}
	l.lines = append(l.lines, dedent(line, l.width))
	return false, false
}

func (l *liftedFence) String() string {
	return codeFence(strings.Join(l.lines, "\n"), l.info)
}

// codeFence puts text in a fenced block opened at column 0 with a fence
// longer than any backtick run in it, so no line of it can close the block.
func codeFence(text, info string) string {
	n := 3
	for i := 0; i < len(text); {
		if run := backtickRun(text, i); run > 0 {
			if run >= n {
				n = run + 1
			}
			i += run
			continue
		}
		i++
	}
	fence := strings.Repeat("`", n)
	if text == "" {
		return fence + info + "\n" + fence + "\n"
	}
	return fence + info + "\n" + text + "\n" + fence + "\n"
}

// codeSpan shows text as inline code that nothing in it can end early.
func codeSpan(text string) string {
	text = strings.Join(strings.Fields(normalizeLineEnds(text)), " ")
	n := 1
	for i := 0; i < len(text); {
		if run := backtickRun(text, i); run > 0 {
			if run >= n {
				n = run + 1
			}
			i += run
			continue
		}
		i++
	}
	if strings.HasPrefix(text, "`") || strings.HasSuffix(text, "`") {
		text = " " + text + " "
	}
	fence := strings.Repeat("`", n)
	return fence + text + fence
}

// columns is the width of a line prefix, a tab advancing to the next stop
// of four.
func columns(s string) int {
	w := 0
	for _, c := range []byte(s) {
		if c == '\t' {
			w += 4 - w%4
		} else {
			w++
		}
	}
	return w
}

// dedent removes up to width columns of leading blanks.
func dedent(line string, width int) string {
	col := 0
	for i := 0; i < len(line); i++ {
		if col >= width {
			return line[i:]
		}
		switch line[i] {
		case ' ':
			col++
		case '\t':
			next := col + 4 - col%4
			if next > width {
				return strings.Repeat(" ", next-width) + line[i+1:]
			}
			col = next
		default:
			return line[i:]
		}
	}
	return ""
}

// neutralizeLine escapes one line outside a fence. A backtick run with no
// closing run on the line becomes an entity, so no code span reaches from
// one line into the next. A line indented four columns may be an indented
// code block, so it otherwise only gets invisible breaks. Other lines get
// entities outside their code spans, and a span is kept as written only when
// trust is set and trustSpan allows it.
func neutralizeLine(line string, trust bool) string {
	start := containerPrefix(line)
	prefix, rest := line[:start], line[start:]
	indented := indentWidth(line) >= 4
	if run := fenceRun(rest); run != "" {
		if indented {
			rest = zeroWidthSpace + rest
		} else {
			rest = strings.Repeat(entityFor(run[0]), len(run)) + rest[len(run):]
		}
	}
	if len(rest) > 1 && rest[0] == '/' && isASCIILetter(rest[1]) {
		if indented {
			rest = zeroWidthSpace + rest
		} else {
			rest = "&#47;" + rest[1:]
		}
	}
	rest = escapeUnpairedRuns(escapeLinkedBackticks(rest))
	if indented {
		return prefix + breakConstructs(rest)
	}
	// GFM splits a table row at every pipe, code spans included.
	trust = trust && !strings.Contains(line, "|")
	return prefix + escapeOutsideSpans(rest, start == 0 || isSpace(prefix[len(prefix)-1]), trust)
}

// escapeLinkedBackticks turns into entities the backticks GitHub may take
// into a bare URL: those from a "://" or "www." outside a code span to the
// end of its word. Taken into a link, a backtick would no longer pair with
// the one codeSpans pairs it with. A span opened before the URL starts is
// code first, as CommonMark reads it left to right.
func escapeLinkedBackticks(s string) string {
	if !strings.Contains(s, "`") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			b.WriteString(s[i : i+2])
			i += 2
		case s[i] == '`':
			run := backtickRun(s, i)
			end := i + run
			if close := closingRun(s, end, run); close >= 0 {
				end = close + run
			}
			b.WriteString(s[i:end])
			i = end
		case strings.HasPrefix(s[i:], "://") || (i+4 <= len(s) && strings.EqualFold(s[i:i+4], "www.")):
			for ; i < len(s) && !isSpace(s[i]); i++ {
				switch {
				case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
					b.WriteString(s[i : i+2])
					i++
				case s[i] == '`':
					b.WriteString("&#96;")
				default:
					b.WriteByte(s[i])
				}
			}
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// escapeUnpairedRuns turns every backtick outside the line's code spans
// into an entity, scanning the way codeSpans does.
func escapeUnpairedRuns(s string) string {
	spans := codeSpans(s)
	if !strings.Contains(s, "`") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		switch {
		case len(spans) > 0 && spans[0][0] == i:
			b.WriteString(s[i:spans[0][1]])
			i = spans[0][1]
			spans = spans[1:]
		case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			b.WriteString(s[i : i+2])
			i += 2
		case s[i] == '`':
			b.WriteString("&#96;")
			i++
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

func entityFor(c byte) string {
	if c == '`' {
		return "&#96;"
	}
	return "&#126;"
}

// containerPrefix is the length of the leading blanks, quote markers and
// list markers, after which a line's content starts.
func containerPrefix(line string) int {
	i := 0
	for i < len(line) {
		switch c := line[i]; {
		case c == ' ' || c == '\t' || c == '>':
			i++
		case (c == '-' || c == '+' || c == '*') && i+1 < len(line) && isSpace(line[i+1]):
			i += 2
		case '0' <= c && c <= '9':
			j := i
			for j < len(line) && '0' <= line[j] && line[j] <= '9' {
				j++
			}
			if j+1 < len(line) && (line[j] == '.' || line[j] == ')') && isSpace(line[j+1]) {
				i = j + 2
				continue
			}
			return i
		default:
			return i
		}
	}
	return i
}

// indentWidth is the line's leading whitespace in columns, tabs to four.
func indentWidth(line string) int {
	w := 0
	for _, c := range []byte(line) {
		switch c {
		case ' ':
			w++
		case '\t':
			w += 4 - w%4
		default:
			return w
		}
	}
	return w
}

// codeSpans finds the code spans of one line as CommonMark pairs them: a
// backslash escapes the next punctuation outside a span, and a run of
// backticks closes at the next run of the same length.
func codeSpans(s string) [][2]int {
	var spans [][2]int
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			i += 2
		case s[i] == '`':
			run := backtickRun(s, i)
			end := closingRun(s, i+run, run)
			if end < 0 {
				i += run
				continue
			}
			spans = append(spans, [2]int{i, end + run})
			i = end + run
		default:
			i++
		}
	}
	return spans
}

// trustSpan reports whether the code span starting at s[start] renders as
// code with its content as written. Every backtick run outside a span is an
// entity, so CommonMark pairs the runs of a paragraph line by line exactly
// as codeSpans does, and the span lies on one line. Every < and every link
// outside spans is escaped or holds no backtick, so no tag, autolink or
// link destination can contain the span. A table cell boundary inside it
// is ruled out by the caller. What is left is a bare URL or address GitHub
// links by scanning forward from text before the span, so a span right
// after one is not trusted.
func trustSpan(s string, start int) bool {
	word := s[strings.LastIndexAny(s[:start], " \t")+1 : start]
	return !strings.ContainsAny(word, ":@") && !strings.Contains(strings.ToLower(word), "www.")
}

func backtickRun(s string, i int) int {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	return n
}

// closingRun returns where the next run of exactly n backticks starts at or
// after from, or -1.
func closingRun(s string, from, n int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := backtickRun(s, i)
		if run == n {
			return i
		}
		i += run
	}
	return -1
}

// escapeOutsideSpans entity-escapes the prose of a line and breaks the
// constructs inside its code spans invisibly, or keeps a span as written
// when trust is set and trustSpan allows it. Kept as they are: autolinks to
// http(s), ftp or mailto, and inline links whose destination stays on
// GitHub or the server.
// afterSpace says the text follows the start of a line or a blank.
func escapeOutsideSpans(s string, afterSpace, trust bool) string {
	var b strings.Builder
	spans := codeSpans(s)
	urlEnd := -1
	for i := 0; i < len(s); {
		if len(spans) > 0 && spans[0][0] == i {
			if trust && trustSpan(s, i) {
				b.WriteString(s[i:spans[0][1]])
			} else {
				b.WriteString(breakConstructs(s[i:spans[0][1]]))
			}
			i = spans[0][1]
			spans = spans[1:]
			continue
		}
		c := s[i]
		next := byte(0)
		if i+1 < len(s) {
			next = s[i+1]
		}
		if i > urlEnd {
			if n := bareURLLen(b.String(), s[i:], afterSpace); n > 0 {
				urlEnd = i + n
			}
		}
		switch {
		case c == '\\' && isASCIIPunct(next) && next != '@':
			b.WriteString(s[i : i+2])
			i += 2
			continue
		case c == '<':
			if n := autolinkLen(s[i:]); n > 0 {
				b.WriteString(s[i : i+n])
				i += n
				continue
			}
			b.WriteString("&lt;")
		case c == '!' && next == '[':
			b.WriteString("&#33;")
		case c == ']' && next == '(':
			if n := allowedLinkTail(s[i+1:]); n > 0 {
				b.WriteString(s[i : i+1+n])
				i += 1 + n
				continue
			}
			b.WriteString("]&#40;")
			i++
		case c == ']' && next == '[':
			b.WriteString("]&#91;")
			i++
		case c == ']' && next == ':':
			b.WriteString("]&#58;")
			i++
		case c == '@' && mentionAt(s, i) && i < urlEnd:
			b.WriteString("%40")
		case c == '@' && mentionAt(s, i):
			b.WriteString("@" + zeroWidthSpace)
		case c == '&' && atEntityLen(s[i:]) > 0:
			n := atEntityLen(s[i:])
			b.WriteString(s[i:i+n] + zeroWidthSpace)
			i += n
			continue
		default:
			b.WriteByte(c)
		}
		i++
	}
	return b.String()
}

// breakConstructs puts a zero-width space inside every construct GitHub
// would act on, for text that may be code: it stays invisible there and
// leaves nothing live if the text is prose after all.
func breakConstructs(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		next := byte(0)
		if i+1 < len(s) {
			next = s[i+1]
		}
		b.WriteByte(c)
		switch {
		case c == '<' && (isASCIILetter(next) || next == '/' || next == '!' || next == '?'),
			c == '!' && next == '[',
			c == ']' && (next == '(' || next == '[' || next == ':'),
			c == '@' && mentionAt(s, i):
			b.WriteString(zeroWidthSpace)
		case c == '&' && atEntityLen(s[i:]) > 0:
			n := atEntityLen(s[i:])
			b.WriteString(s[i+1:i+n] + zeroWidthSpace)
			i += n - 1
		}
	}
	return b.String()
}

// mentionAt reports whether the @ at i may start a GitHub mention: a name
// character, or a character reference or backslash that may render as one,
// follows and no letter or digit precedes it (an underscore may close
// emphasis, which leaves the @ opening its text).
func mentionAt(s string, i int) bool {
	if i+1 >= len(s) || !(isASCIIAlnum(s[i+1]) || s[i+1] == '&' || s[i+1] == '\\') {
		return false
	}
	return i == 0 || !isASCIIAlnum(s[i-1])
}

// atEntityLen is the length of a character reference for @ at the start of
// s, which renders as an @ that GitHub would read as a mention, or 0.
func atEntityLen(s string) int {
	end := strings.IndexByte(s, ';')
	if end < 2 || end > 10 {
		return 0
	}
	if html.UnescapeString(s[:end+1]) != "@" {
		return 0
	}
	return end + 1
}

// bareURLRe is a bare URL GitHub likely links: a scheme, a dotted host,
// then a path of printable ASCII that holds no markup.
var bareURLRe = regexp.MustCompile(`^(?i:https?)://[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+/[^\x00-\x20\x7f-\x{10FFFF}<>\x60\[\]()"'*]*`)

// bareURLLen is the length of a bare URL that opens rest when written
// follows the start of a line or a blank, else 0. An @ in it is
// percent-encoded rather than broken, so the link still leads where it says
// and shows no mention if GitHub does not link it.
func bareURLLen(written, rest string, afterSpace bool) int {
	if (written == "" && !afterSpace) || (written != "" && !isSpace(written[len(written)-1])) {
		return 0
	}
	return len(bareURLRe.FindString(rest))
}

// autolinkLen is the length of a CommonMark autolink to an http(s), ftp or
// mailto URI at the start of s, or 0. One holding a backtick is refused so
// it cannot move where a code span starts.
func autolinkLen(s string) int {
	colon := strings.IndexByte(s, ':')
	if colon < 0 {
		return 0
	}
	switch strings.ToLower(s[1:colon]) {
	case "http", "https", "ftp", "mailto":
	default:
		return 0
	}
	for i := colon + 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '>':
			return i + 1
		case c <= ' ' || c == '<' || c == '`':
			return 0
		}
	}
	return 0
}

// allowedLinkTail is the length of "(destination)" at the start of s when
// the destination, with its entities decoded, is one linkAllowed accepts and
// holds nothing that would be markup if the brackets were not a link. It is
// 0 otherwise, also for a title or a destination on the next line.
func allowedLinkTail(s string) int {
	if s == "" || s[0] != '(' {
		return 0
	}
	end := strings.IndexByte(s, ')')
	if end < 0 {
		return 0
	}
	dest := s[1:end]
	decoded := html.UnescapeString(dest)
	for _, d := range []string{dest, decoded} {
		for _, c := range []byte(d) {
			if c <= ' ' || c >= 0x7f || strings.IndexByte("()<>`\\\"'[]!@", c) >= 0 {
				return 0
			}
		}
	}
	if !linkAllowed(decoded) {
		return 0
	}
	return end + 1
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' }

func isASCIILetter(c byte) bool { return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') }

func isASCIIAlnum(c byte) bool { return isASCIILetter(c) || ('0' <= c && c <= '9') }

func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}

// linkAllowed reports whether a link destination stays on GitHub or the
// server (BASE_URL): relative links and http(s) links to those hosts.
func linkAllowed(dest string) bool {
	dest = strings.TrimSpace(dest)
	if i := strings.IndexAny(dest, " \t"); i >= 0 {
		dest = dest[:i]
	}
	dest = strings.TrimSuffix(strings.TrimPrefix(dest, "<"), ">")
	u, err := url.Parse(dest)
	if err != nil {
		return false
	}
	if u.Scheme == "" && u.Host == "" {
		// Browsers read a backslash as a slash, so "/\host" leaves the site.
		return !strings.HasPrefix(strings.ReplaceAll(dest, "\\", "/"), "//")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Host)
	if host == "github.com" || host == "www.github.com" {
		return true
	}
	base, err := url.Parse(strings.TrimSpace(os.Getenv("BASE_URL")))
	return err == nil && base.Host != "" && strings.EqualFold(base.Host, u.Host)
}
