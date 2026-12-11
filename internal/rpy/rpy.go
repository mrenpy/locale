// Package rpy parses and generates Ren'Py translation (.rpy) files.
//
// Supported block types:
//
//	# game/script.rpy:19
//	translate <lang> <renpy_id>:
//
//	    # voice "a.ogg"          (optional statements preceding the say line)
//	    # s happy "original"     (the original say statement, commented out)
//	    voice "a.ogg"
//	    s happy "translated" nointeract
//
//	translate <lang> strings:
//
//	    # script.rpy:2
//	    old "original"
//	    new "translated"
//
// `translate <lang> python:` and `translate <lang> style ...:` blocks carry
// code, not text, and are skipped.
package rpy

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"locale/internal/qa"
)

// KindDialog is a `translate <lang> <id>:` dialogue block.
// KindStrings is a `translate <lang> strings:` old/new block.
const (
	KindDialog  = "dialog"
	KindStrings = "strings"
)

// Entry is a single localizable string extracted from (or emitted to) a .rpy file.
type Entry struct {
	Kind      string // KindDialog or KindStrings
	Lang      string // target language code, e.g. "russian"
	RenpyID   string // dialogue block id, e.g. "start_915cb944"; empty for KindStrings
	Source    string // original (unescaped) text
	Target    string // translation (unescaped) text, may be empty
	Speaker   string // say-statement prefix, e.g. `s`, `m happy`, `"Sylvie"`; empty for narration
	SayFlags  string // whatever follows the text, e.g. "nointeract" or "with vpunch"
	Pre       string // statements preceding the say line (e.g. `voice "a.ogg"`), newline-separated
	SourceRef string // location comment, e.g. "game/script.rpy:19"
	Seq       int    // order of appearance in the source file
	HasTarget bool   // a `new`/say line was present (target may still be empty)
}

var (
	reTranslate = regexp.MustCompile(`^translate\s+(\w+)\s+(\w+)\s*:\s*(?:#.*)?$`)
	reRef       = regexp.MustCompile(`^\S+:\d+$`)
	// who part of a say statement: a (dotted) name plus optional image
	// attributes, e.g. `e`, `e happy`, `e @ happy -sad`.
	reWho = regexp.MustCompile(`^[\pL_][\pL\pN_.]*(?:\s+[\pL\pN_@.\-]+)*$`)
	// image attributes between a quoted speaker and the text, e.g. `happy` or `@ happy -sad`.
	reAttrs = regexp.MustCompile(`^[\pL\pN_@.\-]+(?:\s+[\pL\pN_@.\-]+)*$`)
)

// Statements that look like `word "string"` but are not dialogue.
var notSay = map[string]bool{
	"voice": true, "play": true, "queue": true, "stop": true, "show": true,
	"scene": true, "hide": true, "call": true, "jump": true, "pause": true,
	"window": true, "with": true, "image": true, "define": true, "default": true,
	"old": true, "new": true,
}

// Clause words that follow a say line's text rather than naming sprite attributes
// of a quoted speaker (e.g. `"Hello" with "dissolve"`).
var notAttr = map[string]bool{
	"nointeract": true, "id": true, "multiple": true,
	"at": true, "as": true, "behind": true, "onlayer": true, "zorder": true,
}

// Parse parses the contents of a Ren'Py translation file and returns all
// entries in order of appearance. filename is informational only.
func Parse(filename string, data []byte) ([]Entry, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	var (
		entries []Entry
		seq     int

		inBlock, isStrings bool
		lang, blockID      string
		headerRef          string // `# file:line` at column 0 belongs to the next block
		ref                string

		comments []string // dialog block: commented-out original statements
		stmts    []string // dialog block: live statements
		cur      *Entry   // strings block: `old` waiting for its `new`
	)

	flushStrings := func() {
		if cur != nil {
			cur.Seq = seq
			entries = append(entries, *cur)
			cur = nil
			seq++
		}
	}

	flushDialog := func() {
		defer func() { comments, stmts = nil, nil }()

		// The original text is the last commented-out say statement.
		var srcWho, src, srcFlags string
		srcAt := -1
		for i := len(comments) - 1; i >= 0; i-- {
			if w, t, rest, ok := parseSay(comments[i]); ok {
				srcWho, src, srcFlags, srcAt = w, unescapeSay(t), rest, i
				break
			}
		}

		e := Entry{Kind: KindDialog, Lang: lang, RenpyID: blockID, Source: src, SourceRef: ref}
		// scan from the end just like the original comments so trailing
		// statements (`$ met = True`, `nvl clear`) do not drop the translation
		for i := len(stmts) - 1; i >= 0; i-- {
			if w, t, rest, ok := parseSay(stmts[i]); ok {
				e.Speaker, e.Target, e.SayFlags, e.HasTarget = w, unescapeSay(t), rest, true
				e.Pre = strings.Join(stmts[:i], "\n")
				// a hand-edited line may drop what the original carried
				if e.Speaker == "" {
					e.Speaker = srcWho
				}
				if e.SayFlags == "" {
					e.SayFlags = srcFlags
				}
				break
			}
		}
		if !e.HasTarget {
			if srcAt < 0 {
				return // nothing translatable in this block
			}
			e.Speaker, e.SayFlags = srcWho, srcFlags
			e.Pre = strings.Join(comments[:srcAt], "\n")
		}
		e.Seq = seq
		entries = append(entries, e)
		seq++
	}

	endBlock := func() {
		if !inBlock {
			return
		}
		if isStrings {
			flushStrings()
		} else {
			flushDialog()
		}
		inBlock = false
	}

	for len(data) > 0 {
		var rawBytes []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			rawBytes, data = data[:i], data[i+1:]
		} else {
			rawBytes, data = data, nil
		}
		rawBytes = bytes.TrimRight(rawBytes, "\r \t")
		if len(rawBytes) == 0 {
			continue
		}
		line := string(rawBytes)
		trimmed := strings.TrimSpace(line)

		if line[0] != ' ' && line[0] != '\t' { // column 0
			if strings.HasPrefix(trimmed, "#") {
				// comments never end a block; `# file:line` labels the next one
				if c := strings.TrimSpace(trimmed[1:]); reRef.MatchString(c) {
					headerRef = c
				}
				continue
			}
			endBlock()
			if m := reTranslate.FindStringSubmatch(line); m != nil && m[2] != "python" && m[2] != "style" {
				lang, blockID = m[1], m[2]
				isStrings = blockID == "strings"
				inBlock = true
				ref = headerRef
			}
			headerRef = ""
			continue
		}

		if !inBlock {
			continue
		}

		if strings.HasPrefix(trimmed, "#") {
			c := strings.TrimSpace(trimmed[1:])
			switch {
			case reRef.MatchString(c):
				ref = c
			case c != "" && !isStrings:
				comments = append(comments, c)
			}
			continue
		}

		if !isStrings {
			stmts = append(stmts, trimmed)
			continue
		}

		kw, rest, _ := strings.Cut(trimmed, " ")
		if kw != "old" && kw != "new" {
			continue
		}
		if kw == "old" {
			flushStrings() // previous `old` had no `new`, even if this `old` is skipped
		}
		rest = strings.TrimSpace(rest)
		body, n, ok := readString(rest)
		if !ok {
			if kw == "old" {
				ref = ""
			} else {
				flushStrings()
			}
			continue
		}
		if tail := strings.TrimSpace(rest[n:]); tail != "" && !strings.HasPrefix(tail, "#") {
			if kw == "old" {
				ref = ""
			} else {
				flushStrings()
			}
			continue
		}
		val := unescapeStr(body)
		if kw == "old" {
			cur = &Entry{Kind: KindStrings, Lang: lang, Source: val, SourceRef: ref}
			ref = ""
		} else if cur != nil {
			cur.Target, cur.HasTarget = val, true
			flushStrings()
		}
	}
	endBlock()

	return entries, nil
}

// readString reads a quoted string literal at the start of s and returns its
// raw (still escaped) body and the number of bytes consumed. Single-line
// triple-quoted literals ("""...""" or three single quotes) are recognized;
// unclosed or multiline ones fail instead of matching the first two quotes as
// an empty string.
func readString(s string) (body string, n int, ok bool) {
	if s == "" || (s[0] != '"' && s[0] != '\'') {
		return "", 0, false
	}
	q := s[0]
	if len(s) >= 3 && s[1] == q && s[2] == q {
		for i := 3; i < len(s); i++ {
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == q && i+2 < len(s) && s[i+1] == q && s[i+2] == q {
				return s[3:i], i + 3, true
			}
		}
		return "", 0, false
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case q:
			return s[1:i], i + 1, true
		}
	}
	return "", 0, false
}

// parseSay splits a say statement `[who [attributes]] "what" [rest]`.
// what is returned raw (still escaped).
func parseSay(stmt string) (who, what, rest string, ok bool) {
	i := strings.IndexAny(stmt, `"'`)
	if i < 0 {
		return
	}
	who = strings.TrimSpace(stmt[:i])
	if who != "" {
		first, _, _ := strings.Cut(who, " ")
		if !reWho.MatchString(who) || notSay[first] {
			return "", "", "", false
		}
	}
	body, n, ok := readString(stmt[i:])
	if !ok {
		return "", "", "", false
	}
	rest = strings.TrimSpace(stmt[i+n:])
	if who == "" && rest != "" {
		// `"Sylvie" "Hello"` or `"Sylvie" happy "Hello"` — the speaker is
		// given as a string literal, optionally followed by sprite attributes.
		if body2, n2, ok2 := readString(rest); ok2 {
			return stmt[i : i+n], body2, strings.TrimSpace(rest[n2:]), true
		}
		if j := strings.IndexAny(rest, `"'`); j > 0 {
			attrs := strings.TrimSpace(rest[:j])
			first, _, _ := strings.Cut(attrs, " ")
			if attrs != "" && reAttrs.MatchString(attrs) && !notSay[first] && !notAttr[first] {
				if body2, n2, ok2 := readString(rest[j:]); ok2 {
					return stmt[i:i+n] + " " + attrs, body2, strings.TrimSpace(rest[j+n2:]), true
				}
			}
		}
	}
	return who, body, rest, true
}

// reMarkup matches Ren'Py text tags, interpolations, % placeholders and their
// doubled escapes, using the same grammar as package qa.
var reMarkup = qa.Token

// HasWords reports whether s contains letters outside of text tags and
// interpolations. "...", "[config.version]" or "{w}" have nothing to
// translate, so a translation equal to such a source is a real one.
func HasWords(s string) bool {
	for _, r := range reMarkup.ReplaceAllString(s, "") {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// ---------- escaping ----------
//
// Ren'Py uses two different string syntaxes in translation files:
//
//   - say statements go through the Ren'Py lexer: runs of spaces collapse,
//     `\n` is a newline, `\ ` an explicit space, `\{ \[ \%` literal brackets,
//     and any other escaped character stands for itself;
//   - `old`/`new` strings are Python string literals.

// unescapeSay decodes the body of a say-statement string.
func unescapeSay(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' {
			if !prevSpace {
				b.WriteByte(' ')
			}
			prevSpace = true
			continue
		}
		prevSpace = false
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case '{':
			b.WriteString("{{")
		case '[':
			b.WriteString("[[")
		case '%':
			b.WriteString("%%")
		case 'u':
			if r, n := hexRune(s[i+1:], 4, 1); n > 0 {
				b.WriteRune(r)
				i += n
			} else {
				b.WriteByte('u')
			}
		case 'U':
			if r, n := hexRune(s[i+1:], 8, 8); n > 0 {
				b.WriteRune(r)
				i += n
			} else {
				b.WriteByte('U')
			}
		case 'x':
			if r, n := hexRune(s[i+1:], 2, 2); n > 0 {
				b.WriteRune(r)
				i += n
			} else {
				b.WriteByte('x')
			}
		default:
			b.WriteByte(s[i]) // `\"`, `\\`, `\ `, `\'`, …
		}
	}
	return b.String()
}

// escapeSay encodes text for a double-quoted say-statement string.
func escapeSay(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	prevSpace := false
	for _, r := range s {
		if r == '\t' {
			r = ' '
		}
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r', 0:
			// dropped: line breaks are normalized to \n, and Python rejects NUL bytes in source files
		case ' ':
			if prevSpace {
				b.WriteString(`\ `) // otherwise Ren'Py collapses the run
			} else {
				b.WriteByte(' ')
			}
		default:
			b.WriteRune(r)
		}
		prevSpace = r == ' '
	}
	return b.String()
}

// unescapeStr decodes the body of a Python string literal (old/new lines).
func unescapeStr(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '"', '\'', '\\':
			b.WriteByte(s[i])
		case 'u', 'U', 'x':
			digits := 4
			switch s[i] {
			case 'U':
				digits = 8
			case 'x':
				digits = 2
			}
			if r, n := hexRune(s[i+1:], digits, digits); n > 0 {
				b.WriteRune(r)
				i += n
			} else {
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		default: // unknown escapes keep the backslash, as in Python
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// escapeStr encodes text for a double-quoted Python string literal.
func escapeStr(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\v':
			b.WriteString(`\v`)
		case 0:
			b.WriteString(`\x00`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hexRune reads between min and max hex digits from the start of s.
func hexRune(s string, max, min int) (rune, int) {
	n := 0
	for n < max && n < len(s) && isHex(s[n]) {
		n++
	}
	if n < min {
		return 0, 0
	}
	v, err := strconv.ParseUint(s[:n], 16, 32)
	if err != nil {
		return 0, 0
	}
	r := rune(v)
	if !utf8.ValidRune(r) {
		return 0, 0
	}
	return r, n
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// ---------- export ----------

// sayLine formats a say statement: optional speaker + quoted text + flags.
func sayLine(speaker, text, flags string) string {
	var b strings.Builder
	if speaker != "" {
		b.WriteString(speaker)
		b.WriteString(" ")
	}
	b.WriteString(`"`)
	b.WriteString(escapeSay(text))
	b.WriteString(`"`)
	if flags != "" {
		b.WriteString(" ")
		b.WriteString(flags)
	}
	return b.String()
}

// Export renders entries as Ren'Py translation file content for language lang.
// Entries are expected in display order. Only entries with matching Lang are
// emitted; pass lang="" to emit all.
func Export(entries []Entry, lang string) string {
	var b strings.Builder
	_ = WriteExport(&b, entries, lang)
	return b.String()
}

// WriteExport streams entries as Ren'Py translation file content into w.
// Entries are expected in display order. Only entries with matching Lang are
// emitted; pass lang="" to emit all.
func WriteExport(w io.Writer, entries []Entry, lang string) error {
	var b strings.Builder
	flush := func() error {
		if b.Len() == 0 {
			return nil
		}
		_, err := io.WriteString(w, b.String())
		b.Reset()
		return err
	}
	b.WriteString("# Generated by locale\n\n")

	inStrings := false
	for _, e := range entries {
		if lang != "" && e.Lang != lang {
			continue
		}
		if e.Kind == KindStrings {
			if !inStrings {
				b.WriteString("translate ")
				b.WriteString(e.Lang)
				b.WriteString(" strings:\n\n")
				inStrings = true
			}
			if e.SourceRef != "" {
				b.WriteString("    # ")
				b.WriteString(e.SourceRef)
				b.WriteString("\n")
			}
			b.WriteString(`    old "`)
			b.WriteString(escapeStr(e.Source))
			b.WriteString("\"\n")
			b.WriteString(`    new "`)
			b.WriteString(escapeStr(e.Target))
			b.WriteString("\"\n\n")
		} else {
			inStrings = false

			if e.SourceRef != "" {
				b.WriteString("# ")
				b.WriteString(e.SourceRef)
				b.WriteString("\n")
			}
			b.WriteString("translate ")
			b.WriteString(e.Lang)
			b.WriteString(" ")
			b.WriteString(e.RenpyID)
			b.WriteString(":\n\n")

			var pre []string
			if e.Pre != "" {
				pre = strings.Split(e.Pre, "\n")
			}
			if e.Source != "" {
				for _, p := range pre {
					b.WriteString("    # ")
					b.WriteString(p)
					b.WriteString("\n")
				}
				b.WriteString("    # ")
				b.WriteString(sayLine(e.Speaker, e.Source, e.SayFlags))
				b.WriteString("\n")
			}
			for _, p := range pre {
				b.WriteString("    ")
				b.WriteString(p)
				b.WriteString("\n")
			}
			b.WriteString("    ")
			b.WriteString(sayLine(e.Speaker, e.Target, e.SayFlags))
			b.WriteString("\n\n")
		}
		if b.Len() >= 32<<10 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// TLPath says where, inside game/tl/<language>/, Ren'Py keeps the
// translations of a source file: the same relative path for the game's own
// files ("chapters/one.rpy", with .rpym becoming .rpy), and common.rpy for
// everything that comes from the engine. file is the source location without
// the game/ prefix and the line number; an unknown location goes to other.rpy.
//
// The path is safe to use as an archive entry: it has forward slashes, never
// leaves the directory it is unpacked into, and avoids characters Windows
// does not allow in file names.
func TLPath(file string, engine bool) string {
	if engine {
		return "common.rpy"
	}
	var parts []string
	for _, p := range strings.FieldsFunc(file, func(r rune) bool { return r == '/' || r == '\\' }) {
		p = strings.Map(func(r rune) rune {
			if r < 0x20 || strings.ContainsRune(`<>:"|?*`, r) {
				return '_'
			}
			return r
		}, p)
		if p = strings.TrimRight(strings.TrimSpace(p), "."); p == "" { // also drops "." and ".."
			continue
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "other.rpy"
	}
	path := strings.Join(parts, "/")
	switch {
	case strings.HasSuffix(path, ".rpym"):
		path = strings.TrimSuffix(path, "m")
	case !strings.HasSuffix(path, ".rpy"):
		path += ".rpy"
	}
	return path
}

// ExportName suggests how the archives of a language are named, before
// their ending: "The_Question_russian".
func ExportName(project, lang string) string {
	name := strings.Trim(sanitize(project), "_")
	if name == "" { // e.g. a project name written in Cyrillic
		name = "translation"
	}
	return name + "_" + sanitize(lang)
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
