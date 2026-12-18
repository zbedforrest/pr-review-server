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
// other bot a command. Only a fenced block opened at the start of a line
// after the first is left as it is: the caller may have put the first line
// after text of its own. Everything else is escaped on the assumption that
// it may be prose, so a wrong guess about code shows a stray entity or
// invisible break inside code, never live markup.
func EscapeProseHTML(text string) string {
	return escapeProse(text, false)
}

// escapeProseBlock is EscapeProseHTML for text the caller starts on a line
// of its own, where a fence on the first line is a real fence.
func escapeProseBlock(text string) string {
	return escapeProse(text, true)
}

func escapeProse(text string, startsLine bool) string {
	if !RenderHygieneEnabled() {
		return text
	}
	var b strings.Builder
	fence := ""
	for i, line := range strings.SplitAfter(text, "\n") {
		body := strings.TrimRight(line, "\r\n")
		switch {
		case fence != "":
			if closesFence(body, fence) {
				fence = ""
			}
			b.WriteString(line)
		case (startsLine || i > 0) && fenceOpening(body) != "":
			fence = fenceOpening(body)
			b.WriteString(line)
		default:
			b.WriteString(neutralizeLine(body) + line[len(body):])
		}
	}
	if fence != "" {
		// Closed here so that text the caller appends is not read as code
		// and a later fence of its own does not close this one.
		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(fence + "\n")
	}
	return b.String()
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

// neutralizeLine escapes one line outside a trusted fence. A line indented
// four columns may be an indented code block, so it only gets invisible
// breaks. Other lines get entities outside what look like code spans.
func neutralizeLine(line string) string {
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
	if indented {
		return prefix + breakConstructs(rest)
	}
	return prefix + escapeOutsideSpans(rest, start == 0 || isSpace(prefix[len(prefix)-1]))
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
// constructs inside its code spans invisibly. Kept as they are: autolinks to
// http(s), ftp or mailto, and inline links whose destination stays on
// GitHub or the server.
// afterSpace says the text follows the start of a line or a blank.
func escapeOutsideSpans(s string, afterSpace bool) string {
	var b strings.Builder
	spans := codeSpans(s)
	urlEnd := -1
	for i := 0; i < len(s); {
		if len(spans) > 0 && spans[0][0] == i {
			b.WriteString(breakConstructs(s[i:spans[0][1]]))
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
// character follows and no letter or digit precedes it (an underscore may
// close emphasis, which leaves the @ opening its text).
func mentionAt(s string, i int) bool {
	if i+1 >= len(s) || !isASCIIAlnum(s[i+1]) {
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
