package tabnasyaml

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	jsonic "github.com/tabnas/jsonic/go"
	tabnas "github.com/tabnas/parser/go"
)

// VERSION is this module's version. It MUST equal ts/package.json
// "version": the release orchestrator rewrites both, and
// TestVersionMatchesPackageJSON fails the build if they drift.
const VERSION = "0.5.34"

// YamlOptions configures the YAML parser plugin.
type YamlOptions struct {
	// When true, Parse returns a struct {Meta, Content} instead of bare
	// content. Mirrors the TypeScript `meta` option.
	Meta bool
	// "core": a plain scalar resolves as the YAML 1.2 core schema says
	// (YAML 1.2.2, 10.3.2) and no other way. Without it the plugin also
	// reads the YAML 1.1 booleans (yes, no, on, off) and jsonic's number
	// syntax (1_000, 0b11), as test/yaml-test-schema-deviations.tsv lists.
	// Mirrors the TypeScript `schema` option.
	Schema string
}

// DocMeta holds per-document metadata captured by the stream rule.
type DocMeta struct {
	Directives []string `json:"directives"`
	Explicit   bool     `json:"explicit"`
	Ended      bool     `json:"ended"`
}

// MetaResult is the return shape when YamlOptions.Meta is true.
// Meta is either a *DocMeta (single doc) or []*DocMeta (multi-doc).
// Content is either the doc value (single) or []any (multi-doc).
type MetaResult struct {
	Meta    any `json:"meta"`
	Content any `json:"content"`
}

// Hoisted regex constants — compiling these at package init avoids
// recompiling them inside per-token hot paths.
//
// Each `\s` and `\S` the canonical regexps carry is JAVASCRIPT's class,
// which is not RE2's: RE2's `\s` is the five ASCII blanks, where the
// canonical one is the WhiteSpace and LineTerminator productions. The
// difference decided parses (`%TAG<U+FEFF>!! ...` registers a handle
// canonically and did not here), so the class is written out once, as
// jsSpaceClass, and every pattern uses it. `\b` and `\w` are ASCII in
// both engines and need no help. The canonical `.` stops at a line
// terminator, which RE2's does not, so the explicit-key pattern spells
// that out too.
var (
	structTagPrefixRe  = regexp.MustCompile(`^!!(seq|map|omap|set|pairs|binary|ordered|python/[^` + jsSpaceClass + `]*)\b`)
	yamlTagDirectiveRe = regexp.MustCompile(`^%TAG[` + jsSpaceClass + `]+([^` + jsSpaceClass + `]+)[` + jsSpaceClass + `]+([^` + jsSpaceClass + `]+)`)
	// !!type tag prefix on an explicit (`? `) key (mirrors src/yaml.ts:1457).
	explicitKeyTagRe = regexp.MustCompile(`^!!(\w+)[` + jsSpaceClass + `]+([^\n\r\x{2028}\x{2029}]*)$`)
	// Block scalar indicator used as an explicit key (mirrors src/yaml.ts:1482).
	explicitKeyBlockScalarRe = regexp.MustCompile(`^([|>])([+-]?)([0-9]?)$`)
)

// flowScanState caches incremental flow-collection depth and quote state
// across lex calls so the plain-scalar / newline branches don't rescan
// the source from index 0 on every token (which would be O(n²) overall).
// Its positions are the source's, so they hold across a window's moves.
//
// Mirrors the _flowDepth / _flowScanPos / _inDoubleQuote / _inSingleQuote
// cache in src/yaml.ts.
type flowScanState struct {
	depth         int
	pos           int
	upTo          int
	inDoubleQuote bool
	inSingleQuote bool
}

// reset clears flow scan state at the start of a new parse.

// advanceCol moves the lex point over the first n BYTES of fwd.
//
// SI is a byte offset and CI is a COLUMN, and a column counts characters.
// These used to be the same statement twice — `pnt.SI += n; pnt.CI += n`
// — which charged a 2-byte `é` two columns and a 3-byte `€` three, so
// every diagnostic after a non-ASCII character reported a column past
// where the problem was.
//
// The TypeScript half writes the same expression over UTF-16 indices,
// where it DOES count characters. The two lines look identical, which is
// why this survived a port review: a transliteration is not a port when
// the two languages index strings differently.
//
// utf8.RuneCountInString is what the engine's own matchers use, so the
// two agree by construction. It also matches the engine on malformed
// UTF-8, counting each invalid byte as one rune — a local "is this a
// continuation byte" test does not, and gets a stray 0x80 wrong.
func advanceCol(pnt *tabnas.Point, fwd fwdText, n int) {
	pnt.CI += utf8.RuneCountInString(fwd.sub(0, n))
	pnt.SI += n
}

// advanceColText moves the lex point over text, which the cursor stands
// at the start of.
func advanceColText(pnt *tabnas.Point, text string) {
	pnt.SI += len(text)
	pnt.CI += utf8.RuneCountInString(text)
}

func (s *flowScanState) reset() {
	s.depth = 0
	s.pos = 0
	s.upTo = 0
	s.inDoubleQuote = false
	s.inSingleQuote = false
}

// advance scans the source forward from the cached position to target, a
// source position, updating flow-collection depth and quote state. If
// target is behind the last target the cache is reset.
//
// The scan reads the source the way the lexer does, or text is counted as
// syntax (tabnas/yaml#89; mirrors updateFlowState in src/yaml.ts). A quoted
// region is skipped, and so are the regions where a bracket or a quote is
// ordinary text: a comment, a block scalar's content lines, and, in block
// context, any `{` `[` `"` `'` that does not begin a node. The scan may run
// past target (to the end of a comment or a block scalar), since the lexer
// never stops inside either. Each call goes on from where the last
// stopped, so calling it at every cut, as yamlSource.begin does, reads
// each byte once, as one call would.
func (s *flowScanState) advance(y *yamlSource, target int) {
	if target < s.upTo {
		s.depth = 0
		s.pos = 0
		s.inDoubleQuote = false
		s.inSingleQuote = false
		y.cmScan = 0
		y.cmLastTo = -1
	}
	s.upTo = target
	fi := s.pos
	// The next comment the engine reads, which the scan steps over whole.
	cmAt := -1
	if y.cmScan < len(y.cmFrom) {
		cmAt = y.cmFrom[y.cmScan]
	}
	for ; fi < target; fi++ {
		if cmAt >= 0 && cmAt <= fi {
			inside := false
			for cmAt >= 0 && cmAt <= fi {
				if fi < y.cmTo[y.cmScan] {
					fi = y.cmTo[y.cmScan] - 1
					inside = true
				}
				y.cmLastNode = s.depth == 0 && startsYamlNode(y, y.cmFrom[y.cmScan])
				y.cmLastTo = y.cmTo[y.cmScan]
				y.cmScan++
				cmAt = -1
				if y.cmScan < len(y.cmFrom) {
					cmAt = y.cmFrom[y.cmScan]
				}
			}
			if inside {
				continue
			}
		}
		fc := y.b(fi)
		// Fast path: only ten bytes matter in any state.
		if !flowScanBytes[fc] {
			continue
		}
		if s.inDoubleQuote {
			if fc == '\\' {
				fi++
			} else if fc == '"' {
				s.inDoubleQuote = false
			}
			continue
		}
		if s.inSingleQuote {
			if fc == '\'' {
				if y.at(fi+1) == '\'' {
					fi++ // escaped ''
				} else {
					s.inSingleQuote = false
				}
			}
			continue
		}
		if fc == '#' && (fi == 0 || isYamlSpaceByte(y.b(fi-1))) {
			for c := y.at(fi + 1); c >= 0 && c != '\n' && c != '\r'; c = y.at(fi + 1) {
				fi++
			}
			continue
		}
		if s.depth > 0 {
			switch fc {
			case '{', '[':
				s.depth++
			case '}', ']':
				s.depth--
			case '"':
				s.inDoubleQuote = true
			case '\'':
				// Apostrophes preceded by a word char are not quote openers.
				if fi > 0 {
					pc := y.b(fi - 1)
					if (pc >= 'A' && pc <= 'Z') || (pc >= 'a' && pc <= 'z') || (pc >= '0' && pc <= '9') {
						continue
					}
				}
				s.inSingleQuote = true
			}
			continue
		}
		// Block context: only a node's first character opens anything.
		switch fc {
		case '{', '[', '"', '\'', '|', '>':
			if !startsYamlNode(y, fi) {
				// Inside a plain scalar, which nothing can open until it
				// ends at `: `, ` #` or the end of the line: skip to there.
				fi = plainScalarRest(y, fi) - 1
				continue
			}
			switch fc {
			case '{', '[':
				s.depth++
			case '"':
				s.inDoubleQuote = true
			case '\'':
				s.inSingleQuote = true
			default:
				if end := blockScalarEnd(y, fi); end > fi {
					fi = end - 1
				}
			}
		}
	}
	s.pos = fi
}

// flowScanBytes marks the bytes advance acts on: quotes, the escape
// backslash, the comment mark, flow brackets, and block scalar indicators.
// Every other byte leaves its state unchanged. Mirrors FLOW_SCAN_CHARS in
// src/yaml.ts.
var flowScanBytes = func() (t [256]bool) {
	for _, c := range []byte("\"'\\#{}[]|>") {
		t[c] = true
	}
	return
}()

// bomText is U+FEFF, the byte order mark, in UTF-8.
const bomText = "\uFEFF"

// atLineStart reports whether source position i begins a line: the source
// start, just after a line break, or just after the byte order mark that
// opens the stream. Mirrors atLineStart in src/yaml.ts.
func atLineStart(y *yamlSource, i int) bool {
	return i == 0 || y.at(i-1) == '\n' || y.at(i-1) == '\r' ||
		(i == len(bomText) && y.bomAtStart())
}

func isYamlSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// startsYamlNode reports whether the byte at source position i (block
// context) is the first character of a node: first on its line, or after
// a `: ` / `- ` / `? ` indicator, a `---` marker, or a node property
// (&anchor, !tag) that itself starts a node. Anything else is inside a
// plain scalar. Mirrors startsYamlNode in src/yaml.ts.
func startsYamlNode(y *yamlSource, i int) bool {
	// A comment the engine reads is white space, a line break inside it
	// included: a node may start after it where one may start at it. The
	// only comment that can end here is the last the flow scan passed.
	if y.cmLastTo == i {
		return y.cmLastNode
	}
	p := i - 1
	for p >= 0 && (y.b(p) == ' ' || y.b(p) == '\t') {
		p--
	}
	if p != i-1 && y.cmLastTo == p+1 {
		return y.cmLastNode
	}
	if p < 0 || y.b(p) == '\n' || y.b(p) == '\r' || (p == len(bomText)-1 && y.bomAtStart()) {
		return true
	}
	if p == i-1 {
		return false
	}
	pc := y.b(p)
	if pc == ':' {
		return true
	}
	if pc == '-' || pc == '?' {
		if pc == '-' && p >= 2 && y.b(p-1) == '-' && y.b(p-2) == '-' &&
			(p-3 < 0 || y.b(p-3) == '\n' || y.b(p-3) == '\r') {
			return true
		}
		return startsYamlNode(y, p)
	}
	// The word a node property is: it starts after white space, which the
	// last comment is, with no blank between the two (`/* c */&a [x]`).
	w := p
	for w > 0 && w != y.cmLastTo && !isYamlSpaceByte(y.b(w-1)) {
		w--
	}
	if y.b(w) == '&' || y.b(w) == '!' {
		return startsYamlNode(y, w)
	}
	return false
}

// plainScalarRest returns, from source position i inside a block-context
// plain scalar, the position where it can end: the next line break, a `:`
// followed by whitespace or the end, or a `#` after whitespace. Mirrors
// plainScalarRest in src/yaml.ts.
func plainScalarRest(y *yamlSource, i int) int {
	j := i + 1
	for ; y.has(j); j++ {
		switch y.b(j) {
		case '\n', '\r':
			return j
		case ':':
			if !y.has(j+1) || isYamlSpaceByte(y.b(j+1)) {
				return j
			}
		case '#':
			if y.b(j-1) == ' ' || y.b(j-1) == '\t' {
				return j
			}
		}
	}
	return j
}

// blockStartAt reports whether block structure starts at source position
// i, the first character after a line's leading blanks: a sequence entry
// (`- `), an explicit key (`? `), or an implicit key, quoted or plain,
// which is a scalar its line follows with `: `. A tab among those blanks
// is then a tab in indentation, which YAML forbids (YAML 1.2.2, 6.1): the
// line's depth cannot be read, and the key was once read as its parent's
// sibling. A plain or quoted scalar, a flow collection and a comment may
// follow a tab. Mirrors blockStartAt in src/yaml.ts.
func blockStartAt(y *yamlSource, i int) bool {
	if !y.has(i) {
		return false
	}
	c := y.b(i)
	if c == '\n' || c == '\r' || c == '#' {
		return false
	}
	if c == '-' || c == '?' {
		if !y.has(i+1) || isYamlSpaceByte(y.b(i+1)) {
			return true
		}
	}
	if c == '"' || c == '\'' {
		return quotedKeyAt(y.fwdAt(i), 0)
	}
	switch c {
	case '{', '}', '[', ']', ',':
		return false
	}
	if c == ':' && (!y.has(i+1) || isYamlSpaceByte(y.b(i+1))) {
		return true
	}
	return y.b(plainScalarRest(y, i)) == ':'
}

// blockScalarEnd returns, for a block scalar indicator (| or >, optional
// chomping/indentation indicators, then only a comment) at source position
// i, the position just past its content lines, or i when it is not one.
// Mirrors blockScalarEnd in src/yaml.ts.
func blockScalarEnd(y *yamlSource, i int) int {
	j := i + 1
	explicit := 0
	for k := 0; k < 2; k++ {
		c := y.b(j)
		if c == '+' || c == '-' {
			j++
		} else if c >= '1' && c <= '9' {
			explicit = int(c - '0')
			j++
		}
	}
	for y.b(j) == ' ' || y.b(j) == '\t' {
		j++
	}
	if y.b(j) == '#' {
		for y.has(j) && y.b(j) != '\n' && y.b(j) != '\r' {
			j++
		}
	}
	if y.has(j) && y.b(j) != '\n' && y.b(j) != '\r' {
		return i
	}
	ls := y.lineStart(i)
	if ls == 0 && y.bomAtStart() {
		ls = len(bomText)
	}
	lineIndent := 0
	for y.b(ls+lineIndent) == ' ' {
		lineIndent++
	}
	isRoot := ls+lineIndent == i || y.prefixAt(ls, "---")
	parentIndent := lineIndent
	if isRoot && lineIndent == 0 {
		parentIndent = -1
	}
	pos := j
	if y.b(pos) == '\r' {
		pos++
	}
	if y.b(pos) == '\n' {
		pos++
	}
	blockIndent := -1
	if explicit > 0 {
		// As the block scalar handler does: after a key on the same line
		// (`- a: |2`), the indent the indicator counts from includes each
		// `- ` before the key, not only the line's leading spaces.
		base := parentIndent
		if base < 0 {
			base = 0
		}
		hasColon := false
		for ci := ls + lineIndent; ci < i; ci++ {
			if y.b(ci) == ':' && (y.b(ci+1) == ' ' || y.b(ci+1) == '\t') {
				hasColon = true
				break
			}
		}
		if hasColon {
			si := ls + lineIndent
			for si < i && y.b(si) == '-' && (y.b(si+1) == ' ' || y.b(si+1) == '\t') {
				base += 2
				si += 2
				for si < i && y.b(si) == ' ' {
					base++
					si++
				}
			}
		}
		blockIndent = base + explicit
	}
	end := pos
	for y.has(pos) {
		n := 0
		for y.b(pos+n) == ' ' {
			n++
		}
		c := y.b(pos + n)
		// Content lines are most of a block scalar: find the line end with
		// IndexAny (assembly) over the window rather than byte by byte.
		lineEnd := y.lineEnd(pos + n)
		next := lineEnd
		if y.b(next) == '\r' {
			next++
		}
		if y.b(next) == '\n' {
			next++
		}
		if !y.has(pos+n) || c == '\n' || c == '\r' {
			pos = next
			continue
		}
		if blockIndent < 0 {
			if n <= parentIndent {
				break
			}
			blockIndent = n
		}
		if n < blockIndent {
			break
		}
		if n == 0 && (y.prefixAt(pos, "---") || y.prefixAt(pos, "...")) {
			break
		}
		end = lineEnd
		pos = next
	}
	return end
}

// byteAt is src[k], or 0 past the end.
func byteAt(src string, k int) byte {
	if k < len(src) {
		return src[k]
	}
	return 0
}

// quotedKeyAt reports whether a quoted scalar opens at index i of fwd and
// is a block mapping key: its closing quote is followed, on the same line,
// by `:` and then whitespace or the end of the line. Mirrors quotedKeyAt in
// src/yaml.ts.
func quotedKeyAt(fwd fwdText, i int) bool {
	q := fwd.b(i)
	j := i + 1
	for fwd.has(j) && fwd.b(j) != '\n' && fwd.b(j) != '\r' {
		if q == '"' && fwd.b(j) == '\\' {
			j += 2
			continue
		}
		if fwd.b(j) == q {
			if q == '\'' && fwd.has(j+1) && fwd.b(j+1) == '\'' {
				j += 2
				continue
			}
			break
		}
		j++
	}
	if !fwd.has(j) || fwd.b(j) != q {
		return false
	}
	j++
	for fwd.has(j) && (fwd.b(j) == ' ' || fwd.b(j) == '\t') {
		j++
	}
	return fwd.has(j) && fwd.b(j) == ':' && (!fwd.has(j+1) || isYamlSpaceByte(fwd.b(j+1)))
}

// dqEscapes are the single-character escapes of a double-quoted scalar,
// YAML 1.2's c-ns-esc-char less `x`, `u` and `U`, which take hexadecimal
// digits. Mirrors DQ_ESCAPES in src/yaml.ts.
var dqEscapes = map[byte]string{
	'0': "\x00", 'a': "\x07", 'b': "\b", 't': "\t", '\t': "\t", 'n': "\n",
	'v': "\v", 'f': "\f", 'r': "\r", 'e': "\x1b", ' ': " ", '"': "\"", '/': "/",
	'\\': "\\", 'N': "\u0085", '_': "\u00a0", 'L': "\u2028", 'P': "\u2029",
}

// unquoteWholeScalar returns text with its quotes removed when the whole of
// it is one quoted scalar on one line; otherwise text unchanged. Single
// quotes take a doubled quote. Double quotes take every escape YAML 1.2
// defines: the single characters of dqEscapes, and `\x`, `\u` and `\U`
// with exactly two, four and eight hexadecimal digits, a `\u` high
// surrogate followed by a `\u` low one read as the one character they
// name. A malformed or unknown escape, a lone surrogate or a quote inside
// leaves the text as it is. Mirrors unquoteWholeScalar in src/yaml.ts.
func unquoteWholeScalar(text string) string {
	if len(text) < 2 {
		return text
	}
	q := text[0]
	if (q != '"' && q != '\'') || text[len(text)-1] != q {
		return text
	}
	var b strings.Builder
	last := len(text) - 1
	for j := 1; j < last; j++ {
		c := text[j]
		switch {
		case q == '\'' && c == '\'':
			if text[j+1] != '\'' || j+1 == last {
				return text
			}
			b.WriteByte('\'')
			j++
		case q == '"' && c == '"':
			return text
		case q == '"' && c == '\\':
			j++
			if j >= last {
				return text
			}
			e := text[j]
			if s, ok := dqEscapes[e]; ok {
				b.WriteString(s)
				continue
			}
			width := 0
			switch e {
			case 'x':
				width = 2
			case 'u':
				width = 4
			case 'U':
				width = 8
			}
			cp := dqHexAt(text, j+1, width, last)
			if cp < 0 {
				return text
			}
			j += width
			if e == 'u' && cp >= 0xd800 && cp <= 0xdbff && j+2 < last && text[j+1] == '\\' && text[j+2] == 'u' {
				if low := dqHexAt(text, j+3, 4, last); low >= 0xdc00 && low <= 0xdfff {
					cp = 0x10000 + ((cp - 0xd800) << 10) + (low - 0xdc00)
					j += 6
				}
			}
			if cp > 0x10ffff {
				return text
			}
			// Half of a surrogate pair by itself is what this runtime's
			// double quoted scalar makes of it anywhere else (`"\ud800"`):
			// U+FFFD, which WriteRune writes for a surrogate. It was once
			// refused here, and the key was then read with its quotes.
			b.WriteRune(rune(cp))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// dqHexAt returns the number the width hexadecimal digits at text[at:]
// spell, all of them before end; -1 when they are not that many, or a
// width of 0. Mirrors hexAt in src/yaml.ts.
func dqHexAt(text string, at, width, end int) int {
	if width == 0 || at+width > end {
		return -1
	}
	n := 0
	for k := at; k < at+width; k++ {
		d := text[k]
		switch {
		case d >= '0' && d <= '9':
			n = n*16 + int(d-'0')
		case d >= 'a' && d <= 'f':
			n = n*16 + int(d-'a') + 10
		case d >= 'A' && d <= 'F':
			n = n*16 + int(d-'A') + 10
		default:
			return -1
		}
	}
	return n
}

// Parse parses a YAML string and returns the resulting Go value.
// The returned value can be:
//   - *tabnas.OrderedMap for mappings (insertion-ordered: keys are exposed
//     in source order; use its Get/Has/Len methods, or its exported Keys /
//     Vals fields, to read entries — Vals is the underlying map[string]any
//     when order does not matter)
//   - []any for sequences
//   - float64 for numbers
//   - string for strings
//   - bool for booleans
//   - nil for null or empty input
//
// defaultParser is a lazily-created instance reused by Parse, so repeated
// calls don't rebuild the engine and grammar each time (building the YAML
// grammar dominates a parse — see perf_test.go). Parsing builds a fresh
// context per call and only reads instance state, so the shared instance
// is safe for concurrent use. Mirrors @tabnas/json's Parse.
var (
	defaultOnce   sync.Once
	defaultParser *tabnas.Tabnas
)

func Parse(src string) (any, error) {
	defaultOnce.Do(func() { defaultParser = MakeJsonic() })
	return defaultParser.Parse(src)
}

// MakeJsonic creates a jsonic instance configured for YAML parsing.
// If a YamlOptions is passed, its fields are propagated to the plugin.
// It panics on a Schema the plugin does not know.
func MakeJsonic(opts ...YamlOptions) *tabnas.Tabnas {
	yo := YamlOptions{}
	if len(opts) > 0 {
		yo = opts[0]
	}
	j := jsonic.Make(tabnas.Options{
		String: &tabnas.StringOptions{
			Chars: "`", // Remove single quote from string chars; we handle YAML strings in yamlMatcher
		},
		Lex: &tabnas.LexOptions{
			EmptyResult: nil,
		},
	})

	pluginOpts := map[string]any{"meta": yo.Meta}
	if yo.Schema != "" {
		pluginOpts["schema"] = yo.Schema
	}
	// The plugin refuses a schema it does not know, and this function has
	// no error to return that in. A parser made without the plugin would
	// read YAML as relaxed JSON and say nothing, so a misspelt name
	// panics here, as a grammar that fails to install does. A host that
	// takes the name from outside installs the plugin itself, where Use
	// returns the error.
	if err := j.Use(Yaml, pluginOpts); err != nil {
		panic(err)
	}
	// Read a reader a window at a time (admin ADR-30): the plugin's matcher
	// and text check read the source through the window, reading on where
	// a scan reaches its end, and keep the lines before the cursor that
	// their backward scans read (source.go); jsonic's base cuts its tokens
	// with the engine's own matchers. The window is declared here, on the
	// parser this package makes whole, and not in Yaml, which a host may
	// install beneath matchers of its own.
	yes := true
	j.SetOptions(tabnas.Options{Lex: &tabnas.LexOptions{Window: &yes}})
	return j
}

// yamlValueMapCore holds the plain scalars that are a value and not a
// string under the YAML 1.2 core schema (YAML 1.2.2, 10.3.2).
var yamlValueMapCore = map[string]any{
	"true": true, "True": true, "TRUE": true,
	"false": false, "False": false, "FALSE": false,
	"null": nil, "Null": nil, "NULL": nil,
	"~":    nil,
	".inf": math.Inf(1), ".Inf": math.Inf(1), ".INF": math.Inf(1),
	"+.inf": math.Inf(1), "+.Inf": math.Inf(1), "+.INF": math.Inf(1),
	"-.inf": math.Inf(-1), "-.Inf": math.Inf(-1), "-.INF": math.Inf(-1),
	".nan": math.NaN(), ".NaN": math.NaN(), ".NAN": math.NaN(),
}

// yamlValueMap is the core schema's table and then the YAML 1.1 booleans,
// which the plugin reads too unless the schema option is "core".
var yamlValueMap = func() map[string]any {
	m := make(map[string]any, len(yamlValueMapCore)+12)
	for k, v := range yamlValueMapCore {
		m[k] = v
	}
	for _, k := range []string{"yes", "Yes", "YES", "on", "On", "ON"} {
		m[k] = true
	}
	for _, k := range []string{"no", "No", "NO", "off", "Off", "OFF"} {
		m[k] = false
	}
	return m
}()

// isYamlValue checks if text is a YAML value keyword and returns the value:
// under the core schema its keywords alone, and otherwise the YAML 1.1
// booleans as well.
func isYamlValue(text string, core bool) (any, bool) {
	if core {
		val, ok := yamlValueMapCore[text]
		return val, ok
	}
	val, ok := yamlValueMap[text]
	return val, ok
}

// The plain scalars the core schema reads as a number: a decimal integer,
// an octal one (0o17), a hexadecimal one (0x1f), and a decimal float.
// Every other text is a string under it, `0b11`, `1_000`, `0X1F`, `-0x30`
// and `Infinity` among them. Mirrors CORE_DECIMAL, CORE_OCTAL and
// CORE_HEX in src/yaml.ts.
var (
	coreDecimalRe = regexp.MustCompile(`^[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?$`)
	coreOctalRe   = regexp.MustCompile(`^0o[0-7]+$`)
	coreHexRe     = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
)

// coreNumber is the number the core schema reads text as, and false when
// it reads a string. A decimal is `Number(text)`, which past the double's
// range is an infinity; an octal or hexadecimal one is exact, then rounded
// to the nearest double, as `parseInt` gives it.
func coreNumber(text string) (float64, bool) {
	if coreDecimalRe.MatchString(text) {
		n, err := strconv.ParseFloat(text, 64)
		if err != nil && !strings.Contains(err.Error(), "range") {
			return 0, false
		}
		return n, true
	}
	base := 0
	if coreOctalRe.MatchString(text) {
		base = 8
	} else if coreHexRe.MatchString(text) {
		base = 16
	} else {
		return 0, false
	}
	n, _ := new(big.Int).SetString(text[2:], base)
	v, _ := new(big.Float).SetInt(n).Float64()
	return v, true
}

// parseYamlNumber is the canonical `+text`, which is `Number(text)`: the
// whole trimmed text has to be a StrNumericLiteral. That is narrower than
// strconv in some places (`inf`, `nan` and `1_000` are not numbers to
// JavaScript) and wider in one (leading and trailing JavaScript
// whitespace is skipped, U+FEFF included). Returns the number and true,
// or 0 and false where `Number` gives NaN.
func parseYamlNumber(text string) (float64, bool) {
	t := jsTrim(text)
	if t == "" {
		return 0, true
	}
	if len(t) > 2 && t[0] == '0' {
		radix := 0
		switch t[1] {
		case 'x', 'X':
			radix = 16
		case 'o', 'O':
			radix = 8
		case 'b', 'B':
			radix = 2
		}
		if radix != 0 {
			n, err := strconv.ParseUint(t[2:], radix, 64)
			if err != nil || strings.ContainsAny(t[2:], "_+-") {
				return 0, false
			}
			return float64(n), true
		}
	}
	sign := 1.0
	body := t
	if body[0] == '-' {
		sign = -1
		body = body[1:]
	} else if body[0] == '+' {
		body = body[1:]
	}
	if body == "Infinity" {
		return math.Inf(int(sign)), true
	}
	if !isJSDecimalLiteral(body) {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.TrimSuffix(body, "."), 64)
	if err != nil {
		// Only an overflow can fail here, and JavaScript answers Infinity.
		if strings.Contains(err.Error(), "range") {
			return sign * math.Inf(1), true
		}
		return 0, false
	}
	return sign * n, true
}

// isJSDecimalLiteral is ECMAScript's StrUnsignedDecimalLiteral: digits
// with an optional fraction and exponent, or a fraction alone. No
// separators, no `inf`, no `nan`, and an exponent needs a digit.
func isJSDecimalLiteral(body string) bool {
	i := 0
	integral := 0
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
		integral++
	}
	fractional := 0
	if i < len(body) && body[i] == '.' {
		i++
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
			fractional++
		}
	}
	if integral == 0 && fractional == 0 {
		return false
	}
	if i < len(body) && (body[i] == 'e' || body[i] == 'E') {
		i++
		if i < len(body) && (body[i] == '+' || body[i] == '-') {
			i++
		}
		exponent := 0
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
			exponent++
		}
		if exponent == 0 {
			return false
		}
	}
	return i == len(body)
}

// pruneHold, in the parse context's bag: how many anchored values are open.
// A host that streams a document through transduce's ParserEventSource
// empties each list behind the stream once its rule's close pass has gone
// by, and an anchor is recorded only when its value closes, after the lists
// inside it have closed, so the record would hold them emptied: an alias
// used as a key would then name the emptied text (tabnas/yaml#138). While
// the count is above zero, a source that honours the hold empties no list.
// The key is transduce's, the same in every runtime.
const pruneHold = "pruneHold"

// holdPruning raises or lowers pruneHold by by, one open anchored value at a
// time.
func holdPruning(ctx *tabnas.Context, by int) {
	if ctx.U == nil {
		ctx.U = map[string]any{}
	}
	now, _ := ctx.U[pruneHold].(int)
	ctx.U[pruneHold] = max(0, now+by)
}

// deepCopy performs a structural deep copy of a value, preserving both the
// concrete container type and, for insertion-ordered *tabnas.OrderedMap
// objects, their source key order. Anchors deep-copy their value so a later
// merge or mutation of one alias cannot leak into another. (A JSON
// round-trip would flatten *OrderedMap back to an alphabetical
// map[string]any, silently dropping source order — hence the manual walk.)
func deepCopy(v any) any {
	switch val := v.(type) {
	case *tabnas.OrderedMap:
		out := tabnas.NewOrderedMap()
		out.Sorted = val.Sorted
		for _, k := range val.Keys {
			out.Set(k, deepCopy(val.Vals[k]))
		}
		return out
	case tabnas.OrderedMap:
		return deepCopy(&val)
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = deepCopy(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = deepCopy(item)
		}
		return out
	default:
		return v
	}
}

// isContainer is `typeof value === 'object'` with null left out, as the
// canonical guards on an anchored value read it.
func isContainer(v any) bool {
	switch v.(type) {
	case *tabnas.OrderedMap, tabnas.OrderedMap, map[string]any, []any:
		return true
	}
	return false
}

// openedOnScalar says whether a val opened on a scalar node: a value that
// is neither null, nor undefined, nor a container.
func openedOnScalar(open any) bool {
	return open != nil && !tabnas.IsUndefined(open) && !isContainer(open)
}

// nameAnchors names, in the val's counters, each anchor it claims that its
// close may record as its node: the counter `&name`, whose value is the
// val's own instance number, and the counter `yamlAnchored`, of the same
// value, which marks the val. A host that reads the rule passes (YAML's
// transducer part) knows the anchored val as the one whose `yamlAnchored`
// is its own `i`, keeps the events of its value, and writes them again at
// an alias of a name. An inline anchor on a val that opened on a scalar
// records that scalar or nothing (the val's AC), so it is not named.
// Mirrors nameAnchors in src/yaml.ts.
func nameAnchors(r *tabnas.Rule, anchors []anchorInfo, open any) {
	for _, anchor := range anchors {
		if anchor.inline && openedOnScalar(open) {
			continue
		}
		n := r.EnsureN()
		n["&"+anchor.name] = r.I
		n["yamlAnchored"] = r.I
	}
}

// asStringMap views a parsed object value as a plain map[string]any.
//
// The shared jsonic engine now returns parsed JSON objects as an
// insertion-ordered *tabnas.OrderedMap instead of a bare map[string]any.
// Grammar text is parsed with the stock jsonic parser, so the values this
// module reads back from that parse (the embedded grammar spec) are
// *OrderedMap. This helper unwraps either shape to the underlying map for
// value-only access; callers that reconstruct typed specs from it do not
// depend on key order.
func asStringMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case *tabnas.OrderedMap:
		return m.Vals, true
	case tabnas.OrderedMap:
		return m.Vals, true
	case map[string]any:
		return m, true
	}
	return nil, false
}

// orderedEntries returns the ordered (key, value) entries of a parsed
// object value. Every mapping this plugin builds, block or flow, is a
// *tabnas.OrderedMap, so its keys come in source order. A plain
// map[string]any is handled defensively; it has no order, so its keys come
// in Go's map order.
func orderedEntries(v any) ([]string, map[string]any) {
	switch m := v.(type) {
	case *tabnas.OrderedMap:
		return m.Keys, m.Vals
	case tabnas.OrderedMap:
		return m.Keys, m.Vals
	case map[string]any:
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		return keys, m
	}
	return nil, nil
}

// setNodeKey assigns key→val on a parsed mapping node, whether it is an
// insertion-ordered *OrderedMap (source-order block/flow map) or a plain
// map[string]any (defensive fallback).
func setNodeKey(node any, key string, val any) {
	switch m := node.(type) {
	case *tabnas.OrderedMap:
		m.Set(key, val)
	case map[string]any:
		m[key] = val
	}
}

// getNodeKey is the member at key, or nil when the mapping has none.
func getNodeKey(node any, key string) any {
	switch m := node.(type) {
	case *tabnas.OrderedMap:
		v, _ := m.Get(key)
		return v
	case map[string]any:
		return m[key]
	}
	return nil
}

// storeMember sets a member this grammar stores itself, outside the
// engine's pair rule: a key with no value in a flow mapping, and a
// sequence entry's pair. A key the mapping holds already is combined as
// jsonic's pairval combines one: through the grammar's MapMerge when it
// has one, else merged deep under MapExtend, the default, else replaced by
// the later value; an earlier nil is replaced. So `- a: {b: 1}` and
// `a: {c: 2}` in one sequence entry merge as they do at the root, as the
// canonical TypeScript stores them.
func storeMember(r *tabnas.Rule, ctx *tabnas.Context, key string, val any) {
	if prev := getNodeKey(r.Node, key); prev != nil && !tabnas.IsUndefined(prev) {
		switch cfg := ctx.Cfg; {
		case cfg != nil && cfg.MapMerge != nil:
			val = cfg.MapMerge(prev, val, r, ctx)
		case cfg == nil || cfg.MapExtend:
			val = tabnas.Deep(prev, val)
		}
	}
	setNodeKey(r.Node, key, val)
}

// entryColumn is the column the mapping of a block sequence's entry starts
// at, on the line of the source index at: past the line's indentation and
// every `- ` that leads it, as a block scalar's explicit indent counts its
// key's column. `- a: 1` starts at 2, `-   a: 1` and `- - a: 1` at 4, and
// `- &x a: 1` at 2, where the anchor starts the mapping ahead of its first
// key's own token.
func entryColumn(y *yamlSource, at int) int {
	li := y.lineStart(at)
	if li == 0 && y.bomAtStart() {
		li = len(bomText)
	}
	col, i := 0, li
	for i < at && y.b(i) == ' ' {
		col++
		i++
	}
	for i < at && y.b(i) == '-' && y.has(i+1) && (y.b(i+1) == ' ' || y.b(i+1) == '\t') {
		col += 2
		i += 2
		for i < at && y.b(i) == ' ' {
			col++
			i++
		}
	}
	return col
}

// entryMapIn is the column of the sequence entry's mapping whose pair r's
// value is, when it is the value of one (`- a: ...`): the mapping's keys
// stand at that column, so the value nests only below it, as a block
// mapping's value nests only below its key.
func entryMapIn(r *tabnas.Rule) (int, bool) {
	if r.Parent == nil || r.Parent == tabnas.NoRule || r.Parent.Name != "yamlElemPair" {
		return 0, false
	}
	return toInt(r.K["yamlMapIn"])
}

// applyMergeKeys resolves the YAML `<<` merge key on a parsed mapping node
// in place, the way the canonical TypeScript does: it deletes the `<<`
// entry, then appends each key a merge source holds that the mapping does
// not, source by source and in each source's own order. So the mapping's
// own keys come first, in source order, wherever the `<<` stood among
// them, and the merged keys follow:
//
//	d:
//	  <<: *b      # b is {x: 1}
//	  y: 2        # d is {y: 2, x: 1}, not {x: 1, y: 2}
//
// An explicit key always wins over a merged one, and an earlier source
// over a later one. The node is an insertion-ordered *OrderedMap, block or
// flow, or, defensively, a plain map[string]any, which has no order to
// keep. It answers the keys it merged, in the order it merged them, each
// with the number of the source it came from.
func applyMergeKeys(node any) []mergedKey {
	var merged []mergedKey
	om, ok := node.(*tabnas.OrderedMap)
	if !ok {
		// Plain map: no order to keep; merge by value.
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		mergeVal, hasMerge := m["<<"]
		if !hasMerge {
			return nil
		}
		delete(m, "<<")
		source := 0
		for _, mm := range mergeSources(mergeVal) {
			if !isMapping(mm) {
				continue
			}
			source++
			mkeys, mvals := orderedEntries(mm)
			for _, k := range mkeys {
				if _, exists := m[k]; !exists {
					m[k] = mvals[k]
					merged = append(merged, mergedKey{k, source})
				}
			}
		}
		return merged
	}
	mergeVal, hasMerge := om.Get("<<")
	if !hasMerge {
		return nil
	}
	// Delete, then append: Set adds a key it has not seen at the END, and
	// the explicit keys are already in place, so they keep their order and
	// lead. This port once spliced the merged keys in where the `<<` stood
	// instead, which gave the same members in a different order.
	om.Delete("<<")
	source := 0
	for _, mm := range mergeSources(mergeVal) {
		if !isMapping(mm) {
			continue
		}
		source++
		mkeys, mvals := orderedEntries(mm)
		for _, mk := range mkeys {
			if !om.Has(mk) {
				om.Set(mk, mvals[mk])
				merged = append(merged, mergedKey{mk, source})
			}
		}
	}
	return merged
}

// mergedKey is a key a merge brought and the number of the source it came
// from: 1 for the mapping a `<<` names, and for a sequence, the place of
// the mapping among the sequence's mappings, counted from 1.
type mergedKey struct {
	key    string
	source int
}

// isMapping reports whether a merge source is a mapping, which a merge
// takes members from and counts; any other source brings nothing.
func isMapping(v any) bool {
	switch v.(type) {
	case *tabnas.OrderedMap, tabnas.OrderedMap, map[string]any:
		return true
	}
	return false
}

// mergeSources normalizes a `<<` merge value into the list of source
// mappings to merge, in order. A single mapping merges itself; a sequence
// merges each element (earlier entries take precedence in YAML merge
// semantics, matching first-wins insertion below).
func mergeSources(mergeVal any) []any {
	switch mv := mergeVal.(type) {
	case []any:
		return mv
	default:
		return []any{mergeVal}
	}
}

// jsString is `String(value)` as JavaScript spells it, which is how the
// canonical port turns an alias used as a key into a property name.
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return jsNumberString(x)
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			if item != nil && !tabnas.IsUndefined(item) {
				parts[i] = jsString(item)
			}
		}
		return strings.Join(parts, ",")
	case *tabnas.OrderedMap, tabnas.OrderedMap, map[string]any:
		return "[object Object]"
	}
	if tabnas.IsUndefined(v) {
		return "undefined"
	}
	return fmt.Sprint(v)
}

// jsNumberString is `String(number)` as JavaScript spells it: the shortest
// digits that read back as the same double, in plain decimal while the
// decimal point stays inside (-6, 21] and in exponent form outside it.
func jsNumberString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case f == 0:
		// Catches -0 as well: JavaScript spells both zeros "0".
		return "0"
	case f < 0:
		return "-" + jsNumberString(-f)
	case math.IsInf(f, 1):
		return "Infinity"
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	digits := strings.TrimRight(strings.Replace(mantissa, ".", "", 1), "0")
	if digits == "" {
		digits = "0"
	}
	k := len(digits)
	power, _ := strconv.Atoi(exponent)
	n := power + 1
	switch {
	case k <= n && n <= 21:
		return digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return "0." + strings.Repeat("0", -n) + digits
	}
	sign := "+"
	if n-1 < 0 {
		sign = "-"
	}
	shown := strconv.Itoa(int(math.Abs(float64(n - 1))))
	if k == 1 {
		return digits + "e" + sign + shown
	}
	return digits[:1] + "." + digits[1:] + "e" + sign + shown
}

// extractKey extracts a key value from a token, resolving aliases.
func extractKey(o0 *tabnas.Token, anchors map[string]any) any {
	if o0.Tin == tabnas.TinVL {
		if m, ok := o0.Val.(map[string]any); ok {
			if alias, ok := m["__yamlAlias"].(string); ok {
				if val, exists := anchors[alias]; exists {
					return val
				}
				return "*" + alias
			}
		}
	}
	if o0.Tin == tabnas.TinST || o0.Tin == tabnas.TinTX {
		if s, ok := o0.Val.(string); ok {
			return s
		}
	}
	return o0.Src
}

// anchorInfo holds anchor metadata during parsing.
type anchorInfo struct {
	name   string
	inline bool
}

// isDocMarker checks if the text at index i of fwd starts with --- or ...
// followed by a space, tab, newline, or end of source.
func isDocMarker(fwd fwdText, i int) bool {
	if !fwd.has(i + 2) {
		return false
	}
	if !fwd.prefix(i, "---") && !fwd.prefix(i, "...") {
		return false
	}
	if !fwd.has(i + 3) {
		return true
	}
	next := fwd.b(i + 3)
	return next == '\n' || next == '\r' || next == ' ' || next == '\t'
}

// isDocMarkerNoTab is the document-marker test the canonical writes for
// the line that ENDS A BLOCK SCALAR (src/yaml.ts:576): `---` or `...` at
// indent 0 followed by a newline, a space or the end of the source. It
// is the one of the four marker tests that leaves the tab out, so a
// `---<TAB>` line stays inside the scalar here and ends the document
// everywhere else, which is what isDocMarker says.
func isDocMarkerNoTab(fwd fwdText, i int) bool {
	if !isDocMarkerRun(fwd, i) {
		return false
	}
	if !fwd.has(i + 3) {
		return true
	}
	next := fwd.b(i + 3)
	return next == '\n' || next == '\r' || next == ' '
}

// isDocMarkerRun is three of `-` or three of `.` at index i of fwd, with
// nothing said about what follows: the shape the canonical tests when it
// decides whether a block scalar's final newline is followed by a
// document marker (src/yaml.ts:674).
func isDocMarkerRun(fwd fwdText, i int) bool {
	return fwd.prefix(i, "---") || fwd.prefix(i, "...")
}

// isJSSpace reports whether r is whitespace to JAVASCRIPT: the WhiteSpace
// and LineTerminator productions, which is the set `\s`,
// `String.prototype.trim`, `Number`, `parseInt` and `parseFloat` all skip
// in the canonical plugin. It is not unicode.IsSpace, and the two differ
// in both directions: U+0085 is a space to Go and not to JavaScript, and
// U+FEFF is a space to JavaScript and not to Go. Both decide scalars.
func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ',
		0x00A0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return 0x2000 <= r && r <= 0x200A
}

// jsSpaceClass is the same set as the body of a regexp character class,
// for the patterns that stand in for a canonical `\s` or `\S`.
const jsSpaceClass = `\t\n\v\f\r \x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}`

// trimRight is the canonical `.replace(/\s+$/, "")`, the trailing-space
// strip every scalar handler ends with: it strips JavaScript's whitespace,
// not Go's and not only the two ASCII blanks.
func trimRight(s string) string {
	return strings.TrimRightFunc(s, isJSSpace)
}

// jsTrim is `String.prototype.trim`, over the same set.
func jsTrim(s string) string {
	return strings.TrimFunc(s, isJSSpace)
}

// utf16Window is `text.substring(from, from+count)` where `count` is a
// number of UTF-16 CODE UNITS, which is what the canonical fixed-width
// escape window is counted in, and `end` is where the scan resumes: the
// byte offset `count` units past `from`.
//
// Counting bytes or runes reads the same window only while every
// character in it is one code unit. An astral character is TWO units
// and one rune, so a window holding one takes too much text and leaves
// the cursor too far along; a window whose LAST unit falls inside one
// cuts the character in half. The canonical keeps the HIGH surrogate in
// the window, where it is no hexadecimal digit and so ends `parseInt`'s
// prefix exactly where stopping short of the character does, and leaves
// the LOW surrogate for the next round of the scan, which appends it as
// a character of its own. `splitLow` hands that unit back, because a
// byte offset cannot point between two surrogates; it is -1 when the
// window ends on a character boundary.
func utf16Window(text string, from, count int) (digits string, end int, splitLow int64) {
	if from > len(text) {
		from = len(text)
	}
	units := 0
	offset := 0
	for from+offset < len(text) {
		r, size := utf8.DecodeRuneInString(text[from+offset:])
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if units+width > count {
			if width == 2 && units < count {
				return text[from : from+offset], from + offset, int64(0xDC00 + ((r - 0x10000) & 0x3FF))
			}
			return text[from : from+offset], from + offset, -1
		}
		units += width
		offset += size
		if units == count {
			break
		}
	}
	return text[from : from+offset], from + offset, -1
}

// jsParseInt16 is `parseInt(s, 16)`: skip JavaScript's whitespace, take
// an optional sign and an optional `0x`, then the longest run of
// hexadecimal digits, and answer NaN when there is no digit at all.
func jsParseInt16(s string) float64 {
	t := strings.TrimLeftFunc(s, isJSSpace)
	i := 0
	negative := false
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		negative = t[i] == '-'
		i++
	}
	if i+1 < len(t) && t[i] == '0' && (t[i+1] == 'x' || t[i+1] == 'X') {
		i += 2
	}
	start := i
	value := 0.0
	for i < len(t) {
		d := hexDigitValue(t[i])
		if d < 0 {
			break
		}
		value = value*16 + float64(d)
		i++
	}
	if i == start {
		return math.NaN()
	}
	if negative {
		return -value
	}
	return value
}

func hexDigitValue(b byte) int {
	switch {
	case '0' <= b && b <= '9':
		return int(b - '0')
	case 'a' <= b && b <= 'f':
		return int(b-'a') + 10
	case 'A' <= b && b <= 'F':
		return int(b-'A') + 10
	}
	return -1
}

// jsToUint16 is the `ToUint16` that `String.fromCharCode` applies to its
// argument: NaN and the infinities become zero, and anything else is
// truncated and taken modulo 65536. It never fails, so an unreadable
// window is a NUL and not a refusal.
func jsToUint16(n float64) int64 {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	t := math.Trunc(n)
	m := math.Mod(t, 65536)
	if m < 0 {
		m += 65536
	}
	return int64(m)
}

// jsFromCodePoint is the range check `String.fromCodePoint` makes: it
// THROWS a RangeError for anything that is not a code point, and the
// canonical matcher does not catch it, so the token is never produced
// and the document is refused. `ok` false stands for the throw.
func jsFromCodePoint(n float64) (code int64, ok bool) {
	if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
		return 0, false
	}
	if n < 0 || n > 0x10FFFF {
		return 0, false
	}
	return int64(n), true
}

// jsSubstringLessOneUnit is `text.substring(from, to - 1)` where `to` is
// a byte offset standing in for a UTF-16 code-unit index, so the step
// back is ONE CODE UNIT. `substring` clamps after the subtraction and
// swaps a reversed pair, and both decide values: a typed tag's quoted
// value scan that overran the end by one leaves `to - 1` at the end,
// and an empty value leaves the pair the wrong way round, where the
// canonical yields the opening quote.
//
// One unit back from just past an astral character lands BETWEEN its two
// surrogates, and the canonical keeps the high one. A Go string has no
// place for an unpaired surrogate, so this folds it to the replacement
// character, as `pushCodeUnit` folds an escape naming one. A character
// inside the Basic Multilingual Plane is one unit and one rune, so
// stepping back drops the whole of it in both runtimes. Slicing at
// `to-1` directly did neither: it cut a multibyte character and left
// invalid UTF-8 in the value, and it panicked on the reversed pair.
func jsSubstringLessOneUnit(text string, from, to int) string {
	unit := to - 1
	if unit < 0 {
		unit = 0
	}
	end := runeFloor(text, unit)
	splitAstral := false
	if unit < len(text) && end < unit {
		_, size := utf8.DecodeRuneInString(text[end:])
		splitAstral = size == 4
	}
	from = runeFloor(text, from)
	lo, hi := from, end
	if lo > hi {
		lo, hi = hi, lo
	}
	out := text[lo:hi]
	if splitAstral && from <= end {
		out += "\uFFFD"
	}
	return out
}

// runeFloor is `i` clamped into `text` and moved back to the start of
// the character it falls inside.
func runeFloor(text string, i int) int {
	if i >= len(text) {
		return len(text)
	}
	for i > 0 && !utf8.RuneStart(text[i]) {
		i--
	}
	return i
}

// jsParseInt is `parseInt(s, 10)`: skip JavaScript's whitespace, take an
// optional sign and the longest run of decimal digits, and answer NaN
// when there is no digit. The tag has still been applied when it
// answers NaN, which is why `!!int xyz` is a number and not the text.
func jsParseInt(s string) float64 {
	t := strings.TrimLeftFunc(s, isJSSpace)
	i := 0
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		i++
	}
	start := i
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
	}
	if i == start {
		return math.NaN()
	}
	n, err := strconv.ParseFloat(t[:i], 64)
	if err != nil {
		return math.NaN()
	}
	return n
}

// jsParseFloat is `parseFloat(s)`: the same skip, then the longest
// prefix that is a StrDecimalLiteral, `Infinity` included, and NaN when
// nothing at all reads as one.
func jsParseFloat(s string) float64 {
	t := strings.TrimLeftFunc(s, isJSSpace)
	i := 0
	negative := false
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		negative = t[i] == '-'
		i++
	}
	if strings.HasPrefix(t[i:], "Infinity") {
		if negative {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	digits := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
		digits++
	}
	if i < len(t) && t[i] == '.' {
		i++
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return math.NaN()
	}
	mantissaEnd := i
	if i < len(t) && (t[i] == 'e' || t[i] == 'E') {
		probe := i + 1
		if probe < len(t) && (t[probe] == '+' || t[probe] == '-') {
			probe++
		}
		exponentStart := probe
		for probe < len(t) && t[probe] >= '0' && t[probe] <= '9' {
			probe++
		}
		if probe > exponentStart {
			i = probe
		}
	}
	if i < mantissaEnd {
		i = mantissaEnd
	}
	n, err := strconv.ParseFloat(strings.TrimSuffix(t[:i], "."), 64)
	if err != nil {
		return math.NaN()
	}
	return n
}

// childNode is the node of a rule's child: the rule it pushed, read alone,
// as the canonical port reads `rule.child.node`.
//
// A rule that replaces itself (`r: list`, `r: yamlBlockElem`) hands its
// node on to the rule that replaces it, and the rule pushed first, the
// head of that chain, is the one its pusher holds. A JavaScript array
// aliases by reference, so in the canonical port the head holds every
// element the rules after it appended. A Go slice is a header, so each
// chain writes its grown list back to its head: yamlBlockList and
// yamlBlockElem through `r.Parent.Child` (pushBack), and an implicit list
// (`"a" "b"`), which grows through `r.Parent.Node`, the list rule's own,
// to the val it replaced when it closes (the list rule's before-close).
// A mapping is a pointer every pair shares.
//
// The child is never read past the head, through its `Next` links: under
// a bounded rule history (`rule.history`, which a streaming host sets so
// that a long document's rules are not all kept) the head the pusher holds
// is a snapshot of the child as it ended, linked to no rule after it.
func childNode(r *tabnas.Rule) any {
	child := r.Child
	if child == nil || child == tabnas.NoRule {
		return tabnas.Undefined
	}
	return child.Node
}

// formatKey converts a value to a string suitable for use as a map key.
func formatKey(v any) string {
	switch k := v.(type) {
	case string:
		return k
	case float64:
		if k == float64(int64(k)) {
			return fmt.Sprintf("%d", int64(k))
		}
		return fmt.Sprintf("%g", k)
	case bool:
		if k {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// Yaml is a jsonic plugin that adds YAML parsing support.
func Yaml(j *tabnas.Tabnas, opts map[string]any) error {
	// Install once per instance: a second Use(Yaml) on the same instance,
	// or the plugin listed twice (which Derive then re-runs twice), returns
	// here. Without it the grammar alternates and the val/map/stream state
	// handlers would be registered again over a second set of per-parse
	// state. SetOptions does not re-run plugins, and Derive re-runs them on
	// the child before it copies decorations, so a derived instance
	// installs its own.
	if j.Decoration("yaml-installed") == true {
		return nil
	}

	// The schema a plain scalar resolves by. A name this plugin does not
	// know is refused, so that a misspelling cannot leave the default on.
	core := false
	if opts != nil {
		if v, ok := opts["schema"]; ok && v != nil {
			name, isStr := v.(string)
			if !isStr || (name != "" && name != "core") {
				return fmt.Errorf("yaml: unknown schema %s, expected \"core\"", jsonText(v))
			}
			core = name == "core"
		}
	}

	j.Decorate("yaml-installed", true)

	wantMeta := false
	if opts != nil {
		if v, ok := opts["meta"].(bool); ok {
			wantMeta = v
		}
	}

	TX := j.Token("#TX")
	NR := j.Token("#NR")
	ST := j.Token("#ST")
	VL := j.Token("#VL")
	CL := j.Token("#CL")
	ZZ := j.Token("#ZZ")
	CA := j.Token("#CA")
	CS := j.Token("#CS")
	CB := j.Token("#CB")

	// Register custom tokens.
	IN := j.Token("#IN") // Indent token
	EL := j.Token("#EL") // Element marker (- )
	QM := j.Token("#QM") // YAML `?` explicit-key marker in flow context
	DS := j.Token("#DS") // YAML document start marker (---)
	DE := j.Token("#DE") // YAML document end marker (...)
	DR := j.Token("#DR") // YAML directive line (%YAML / %TAG)
	_ = QM
	_ = DS
	_ = DE
	_ = DR

	KEY := []tabnas.Tin{TX, NR, ST, VL}

	// Shared state for the plugin instance.
	anchors := make(map[string]any)
	var pendingAnchors []anchorInfo
	// Every anchor name the lexer has passed, so an alias can be checked
	// against YAML's rule that its anchor occurs before it. The anchors map
	// cannot answer that: a value is recorded only when its node closes, so
	// `&a [*a]` names an anchor that occurs before it but is not recorded yet.
	declaredAnchors := make(map[string]bool)
	// The anchors whose node is open: claimed by a val that has not closed
	// yet, each with how many such vals hold it. An alias to one of them is
	// inside the node it names (`&a [*a]`), and names a node that would
	// hold itself. The anchors map records a node only when it closes, so
	// the alias once read as nothing, a null where the document has a value.
	openAnchors := make(map[string]int)
	pendingExplicitCL := false
	var pendingTokens []*tabnas.Token
	tagHandles := make(map[string]string)
	// Flag to tell the number matcher to skip, so TextCheck handles the value.
	skipNumberMatch := false
	// Incremental flow-context cache shared between yamlMatcher and handlePlainScalar.
	flowState := &flowScanState{}
	// Stream-rule per-parse accumulators.
	var streamDocs []any
	var streamMeta []*DocMeta
	var streamCurMeta *DocMeta
	// The mapping nodes whose `<<` key was quoted, which is then an
	// ordinary key and not the merge key (mirrors literalMergeKey in
	// src/yaml.ts).
	literalMergeKey := make(map[*tabnas.OrderedMap]bool)

	cfg := j.Config()

	// The source as the matcher and the text check read it, through the
	// lexer's window in a parse from a reader (source.go).
	ys := &yamlSource{}
	// The state a cut begins with, kept so that a cut the engine makes
	// again over a wider window begins from it again (yamlSource.begin).
	var cutPending, cutTokens = 0, []*tabnas.Token(nil)
	var cutExplicitCL, cutSkipNumber bool
	var cutFlow flowScanState
	ys.saveHook = func() {
		cutPending = len(pendingAnchors)
		cutTokens = pendingTokens
		cutExplicitCL = pendingExplicitCL
		cutSkipNumber = skipNumberMatch
		cutFlow = *flowState
	}
	ys.restoreHook = func() {
		pendingAnchors = pendingAnchors[:cutPending]
		pendingTokens = cutTokens
		pendingExplicitCL = cutExplicitCL
		skipNumberMatch = cutSkipNumber
		*flowState = cutFlow
	}

	// ===== TextCheck: handles block scalars, !!tags, and plain scalars =====
	// It runs in a cut the matcher began, so the source is read as the
	// matcher set it up to be.
	//
	// A token this check cut: the cursor past it is placed by its offset,
	// since the engine may cut the next token itself (the source's end)
	// without coming back through the matcher.
	var textCheckCut func(lex *tabnas.Lex) *tabnas.LexCheckResult
	textCheck := func(lex *tabnas.Lex) *tabnas.LexCheckResult {
		r := textCheckCut(lex)
		if r != nil && r.Token != nil {
			ys.place(lex.Cursor())
		}
		return r
	}
	textCheckCut = func(lex *tabnas.Lex) *tabnas.LexCheckResult {
		pnt := lex.Cursor()
		fwd := ys.fwd()
		if !fwd.has(0) {
			return nil
		}
		ch := fwd.b(0)

		// Block scalar: | or >
		if ch == '|' || ch == '>' {
			if r := handleBlockScalar(lex, pnt, ys, fwd, ch); r != nil {
				return r
			}
			// handleBlockScalar returns nil when the indicator is followed by
			// text on the same line (`a: > x`), which YAML forbids. TS does
			// not return there — the block-scalar branch is inline and simply
			// falls through to plain-scalar handling, yielding {"a":"> x"}.
			// Go must fall through too, or it rejects what TS accepts
			// (yaml-test-suite S4GJ).
			return handlePlainScalar(lex, pnt, ys, fwd, flowState, core)
		}

		// !!type tags in text check context
		if ch == '!' && fwd.has(1) && fwd.b(1) == '!' {
			return handleTagInTextCheck(lex, pnt, fwd, tagHandles)
		}

		// Skip special chars that should be handled by other matchers.
		if ch == '{' || ch == '}' || ch == '[' || ch == ']' ||
			ch == ',' || ch == '#' || ch == '\n' || ch == '\r' ||
			ch == '"' || ch == '\'' || ch == '*' || ch == '&' || ch == '!' {
			return nil
		}

		// Colon followed by space/tab/newline/eof is a separator, not text.
		if ch == ':' && (!fwd.has(1) || fwd.b(1) == ' ' || fwd.b(1) == '\t' || fwd.b(1) == '\n' || fwd.b(1) == '\r') {
			return nil
		}

		// Plain scalar — scan to end of line, handling multiline continuation.
		return handlePlainScalar(lex, pnt, ys, fwd, flowState, core)
	}

	// ===== Custom YAML matcher (priority 500000 — before fixed tokens) =====
	// Set when a parse's source holds nothing to read: the end is every
	// token after the one null it reads as.
	blankSource := false

	var yamlMatch func(lex *tabnas.Lex) *tabnas.Token
	yamlMatcher := func(lex *tabnas.Lex, _ *tabnas.Rule) *tabnas.Token {
		// First call of a new parse: reset per-parse state. Mirrors the TS
		// first-call setup. A parse has a lexer of its own, so the lexer
		// tells one parse from the next, as the canonical port's WeakSet of
		// lexers does; the source cannot, since a parse from a reader shows
		// it a window at a time. The source is no longer mutated —
		// directives, --- / ... markers, and explicit keys flow through as
		// #DR / #DS / #DE / #QM tokens.
		first := lex != ys.lex
		if first {
			for k := range anchors {
				delete(anchors, k)
			}
			pendingAnchors = pendingAnchors[:0]
			for k := range declaredAnchors {
				delete(declaredAnchors, k)
			}
			for k := range openAnchors {
				delete(openAnchors, k)
			}
			pendingExplicitCL = false
			skipNumberMatch = false
			pendingTokens = pendingTokens[:0]
			for k := range tagHandles {
				delete(tagHandles, k)
			}
			flowState.reset()
			streamDocs = nil
			streamMeta = nil
			streamCurMeta = nil
			for k := range literalMergeKey {
				delete(literalMergeKey, k)
			}
			blankSource = false
			ys.reset(lex)
		}
		ys.begin(lex, flowState)

		// Empty / whitespace-only / comments-only source: emit one #VL
		// null so the parser yields nil rather than a parse error. As
		// `src.trim() === '' || stripped === ''` asks, and `trim` is
		// JavaScript's: a source of one byte-order mark is empty here, and
		// one of a next-line character is a scalar. The source has been
		// read to its end when it is so.
		if first && ys.blank() {
			pnt := lex.Cursor()
			pnt.Len = 0
			tkn := lex.Token("#VL", VL, nil, "")
			pnt.SI = 0
			// From a reader the cursor's length is the window's again
			// after the cut, so the end the engine would give is given here.
			blankSource = lex.Windowed()
			return tkn
		}
		if blankSource {
			return lex.Token("#ZZ", ZZ, tabnas.Undefined, "")
		}

		tkn := yamlMatch(lex)
		if tkn == nil {
			ys.noteComment()
		}
		if tkn == nil && lex.Windowed() {
			// The engine's matchers take the cursor next, and the text
			// check runs after the number and comment matchers, which read
			// only the window: one that read to its end and declined would
			// have the text check read on and take a number or a comment
			// cut short as text. So the text check's scan is run here
			// first, reading on as it reads, and the cursor put back: the
			// window then holds what each matcher of the cut reads.
			pnt := lex.Cursor()
			si, ri, ci := pnt.SI, pnt.RI, pnt.CI
			ys.dry = true
			textCheck(lex)
			ys.dry = false
			pnt.SI, pnt.RI, pnt.CI = si, ri, ci
		}
		// What this call stepped over without a token of its own (an
		// anchor, a tag) is the window's to drop at the next cut, so hist
		// takes it now; and the cursor past the token is placed by its
		// offset, for a token the engine cuts next without coming back
		// here (the source's end).
		ys.place(lex.Cursor())
		return tkn
	}

	yamlMatch = func(lex *tabnas.Lex) *tabnas.Token {
		pnt := lex.Cursor()

		// A byte order mark opening the stream is not content: step over
		// it without counting a column. atLineStart and the flow scan
		// treat the offset after it as a line start. Every cut made at the
		// source's start steps over it, one the engine makes again over a
		// wider window among them.
		if ys.pos() == 0 && ys.bomAtStart() {
			pnt.SI += len(bomText)
		}

		// Where this pass began: a pass that moves the cursor to the
		// source's end cuts the end token itself (passEnd).
		beganAt := pnt.SI

		// The matchers after this one cut from the cursor as it is. A pass
		// that stepped over something with no token of its own (an anchor,
		// a tag, blanks after a value) and reached the source's end cuts
		// the end token here, as the line break handler does. Left to the
		// engine's matchers, the end was read as a bad token: a document
		// that ended in an anchor or a tag with no node after it was
		// refused. Inside a flow collection the end is left to them: a
		// collection the source ends before closing stays refused.
		passEnd := func() *tabnas.Token {
			ys.place(pnt)
			if pnt.SI != beganAt && !ys.has(ys.pos()) {
				flowState.advance(ys, ys.pos())
				if flowState.depth == 0 {
					return lex.Token("#ZZ", ZZ, tabnas.Undefined, "")
				}
			}
			return nil
		}

		if !ys.has(ys.pos()) {
			return nil
		}

		// Emit pending tokens (from explicit key handling). Each was made
		// in an earlier cut and kept at its source position: it is handed
		// over as a copy in this cut's frame, which the engine adds the
		// window's start to.
		if len(pendingTokens) > 0 {
			tkn := *pendingTokens[0]
			pendingTokens = pendingTokens[1:]
			tkn.SI -= ys.base
			return &tkn
		}

		fwd := ys.fwd()
		if !fwd.has(0) {
			return nil
		}

		// Process YAML features in a loop to handle chaining.
		for {
			if !ys.has(ys.pos()) {
				return passEnd()
			}
			fwd = ys.fwd()
			if !fwd.has(0) {
				return passEnd()
			}

			// The cursor's row and column are its offset's, here where
			// every token of this pass is cut.
			ys.place(pnt)

			// Skip blank lines that contain only tabs (and maybe spaces).
			// YAML treats these as blank lines, but jsonic errors on bare
			// tabs. The line is what lies before the next line break: blank
			// when the run of tabs and spaces at the cursor, a tab among
			// them, reaches it or the source's end.
			if fwd.b(0) == '\t' || fwd.b(0) == ' ' {
				k := 0
				tab := false
				for fwd.has(k) && (fwd.b(k) == ' ' || fwd.b(k) == '\t') {
					if fwd.b(k) == '\t' {
						tab = true
					}
					k++
				}
				if tab && (!fwd.has(k) || fwd.b(k) == '\n' || fwd.b(k) == '\r') {
					// At a line's start the run is a blank line, and its
					// line break goes with it. After something on the line
					// it is trailing white space, and the line break stays
					// for the indent token: `seq:` then a tab, with its
					// entries on the next line, once lost the token.
					skip := k
					if atLineStart(ys, ys.pos()) {
						if fwd.b(k) == '\r' && fwd.b(k+1) == '\n' {
							skip = k + 2
						} else if fwd.has(k) {
							skip = k + 1
						}
					}
					pnt.SI += skip
					continue
				}
				// A tab in the leading blanks of a document's first line,
				// before block structure: the line break handler below
				// refuses it on every later line.
				if tab && atLineStart(ys, ys.pos()) && blockStartAt(ys, ys.pos()+k) {
					tkn := lex.Bad("yaml_tab_indent")
					tkn.Src = fwd.sub(0, k)
					return tkn
				}
			}

			// Emit pending explicit CL token, before the !!type handlers so
			// the CL token appears before the value token.
			if pendingExplicitCL {
				pendingExplicitCL = false
				tkn := lex.Token("#CL", CL, 1, ": ")
				return tkn
			}

			// Alias: *name
			if fwd.b(0) == '*' {
				nameEnd := 1
				for fwd.has(nameEnd) && fwd.b(nameEnd) != ' ' && fwd.b(nameEnd) != '\t' &&
					fwd.b(nameEnd) != '\n' && fwd.b(nameEnd) != '\r' && fwd.b(nameEnd) != ',' &&
					fwd.b(nameEnd) != '{' && fwd.b(nameEnd) != '}' && fwd.b(nameEnd) != '[' &&
					fwd.b(nameEnd) != ']' {
					// A colon ends the name only before a space or a tab, as
					// in the canonical port; elsewhere it is a name character.
					if fwd.b(nameEnd) == ':' && fwd.has(nameEnd+1) &&
						(fwd.b(nameEnd+1) == ' ' || fwd.b(nameEnd+1) == '\t') {
						break
					}
					nameEnd++
				}
				aliasName := fwd.sub(1, nameEnd)
				// YAML 1.2.2, 7.1: "It is an error for an alias node to use
				// an anchor that does not previously occur in the document."
				// Checked here, as a key or as a value, because an alias read
				// as nothing hides a mistyped name.
				if !declaredAnchors[aliasName] {
					tkn := lex.Bad("yaml_undefined_alias")
					tkn.Src = fwd.sub(0, nameEnd)
					return tkn
				}
				// An alias used as a key, before `:` and a blank, the line's
				// end or the source's: the property name its recorded value
				// makes, as the canonical port's `String(anchors[name])`.
				afterAlias := nameEnd
				for fwd.has(afterAlias) && (fwd.b(afterAlias) == ' ' || fwd.b(afterAlias) == '\t') {
					afterAlias++
				}
				isKey := fwd.has(afterAlias) && fwd.b(afterAlias) == ':' &&
					(!fwd.has(afterAlias+1) || fwd.b(afterAlias+1) == ' ' || fwd.b(afterAlias+1) == '\t' ||
						fwd.b(afterAlias+1) == '\n' || fwd.b(afterAlias+1) == '\r')
				if val, ok := anchors[aliasName]; isKey && ok && !tabnas.IsUndefined(val) {
					tkn := lex.Token("#TX", TX, jsString(val), fwd.sub(0, nameEnd))
					advanceCol(pnt, fwd, nameEnd)
					return tkn
				}
				if val, ok := anchors[aliasName]; ok {
					var tkn *tabnas.Token
					switch v := val.(type) {
					case string:
						tkn = lex.Token("#TX", TX, v, fwd.sub(0, nameEnd))
					case float64:
						tkn = lex.Token("#NR", NR, v, fwd.sub(0, nameEnd))
					case bool:
						tkn = lex.Token("#VL", VL, v, fwd.sub(0, nameEnd))
					case nil:
						tkn = lex.Token("#VL", VL, nil, fwd.sub(0, nameEnd))
					default:
						// A mapping or a sequence: its copy, as the
						// canonical port hands one (`JSON.parse(JSON.
						// stringify(val))`), so the token carries the
						// value, and a consumer of the rule passes (a
						// transducer part) sees what the alias names.
						// Deferring the copy to the val rule's close
						// through the marker left the token the same as
						// an alias to nothing, which the passes could not
						// tell apart (tabnas/alchemy#81).
						tkn = lex.Token("#VL", VL, deepCopy(val), fwd.sub(0, nameEnd))
					}
					advanceCol(pnt, fwd, nameEnd)
					return tkn
				}
				// Unknown alias — return as marker.
				tkn := lex.Token("#VL", VL, map[string]any{"__yamlAlias": aliasName}, fwd.sub(0, nameEnd))
				advanceCol(pnt, fwd, nameEnd)
				return tkn
			}

			// Anchor: &name
			if fwd.b(0) == '&' {
				nameEnd := 1
				for fwd.has(nameEnd) && fwd.b(nameEnd) != ' ' && fwd.b(nameEnd) != '\t' &&
					fwd.b(nameEnd) != '\n' && fwd.b(nameEnd) != '\r' && fwd.b(nameEnd) != ',' &&
					fwd.b(nameEnd) != '{' && fwd.b(nameEnd) != '}' && fwd.b(nameEnd) != '[' &&
					fwd.b(nameEnd) != ']' {
					nameEnd++
				}
				anchorName := fwd.sub(1, nameEnd)
				anchorInline := true

				// Check if anchor is standalone (nothing meaningful after it on the line).
				afterAnchor := nameEnd
				for fwd.has(afterAnchor) && (fwd.b(afterAnchor) == ' ' || fwd.b(afterAnchor) == '\t') {
					afterAnchor++
				}
				isStandalone := !fwd.has(afterAnchor) || fwd.b(afterAnchor) == '\n' ||
					fwd.b(afterAnchor) == '\r' || fwd.b(afterAnchor) == '#'

				if isStandalone {
					anchorInline = false
				}

				// Try to capture inline scalar value for the anchor.
				if anchorInline && fwd.has(afterAnchor) {
					peek := fwd.from(afterAnchor)
					var scalarVal any
					pch := byte(0)
					if peek.has(0) {
						pch = peek.b(0)
					}
					if pch == '"' {
						ei := 1
						for peek.has(ei) && peek.b(ei) != '"' {
							if peek.b(ei) == '\\' {
								ei++
							}
							ei++
						}
						raw := peek.sub(1, ei)
						raw = strings.ReplaceAll(raw, "\\n", "\n")
						raw = strings.ReplaceAll(raw, "\\t", "\t")
						raw = strings.ReplaceAll(raw, "\\\\", "\\")
						raw = strings.ReplaceAll(raw, `\"`, `"`)
						scalarVal = raw
					} else if pch == '\'' {
						ei := 1
						for peek.has(ei) && peek.b(ei) != '\'' {
							if peek.has(ei+1) && peek.b(ei) == '\'' && peek.b(ei+1) == '\'' {
								ei++
							}
							ei++
						}
						raw := peek.sub(1, ei)
						raw = strings.ReplaceAll(raw, "''", "'")
						scalarVal = raw
					} else if pch != 0 && pch != '{' && pch != '[' && pch != '\n' && pch != '\r' {
						ei := 0
						for peek.has(ei) && peek.b(ei) != '\n' && peek.b(ei) != '\r' &&
							peek.b(ei) != ',' && peek.b(ei) != '}' && peek.b(ei) != ']' {
							if peek.b(ei) == ':' && (!peek.has(ei+1) || peek.b(ei+1) == ' ' ||
								peek.b(ei+1) == '\t' || peek.b(ei+1) == '\n' || peek.b(ei+1) == '\r') {
								break
							}
							if peek.b(ei) == ' ' && peek.has(ei+1) && peek.b(ei+1) == '#' {
								break
							}
							ei++
						}
						// `peek.substring(0, ei).trim()`: both ends, and
						// JavaScript's set, so a byte-order mark before the
						// scalar is not part of what the alias resolves to.
						raw := jsTrim(peek.sub(0, ei))
						if len(raw) > 0 {
							scalarVal = raw
						}
					}
					if scalarVal != nil {
						ys.record(anchors, anchorName, scalarVal)
					}
				}

				pendingAnchors = append(pendingAnchors, anchorInfo{name: anchorName, inline: anchorInline})
				ys.declare(declaredAnchors, anchorName)

				// Check whether the anchor is the first content on its line
				// (only whitespace precedes it), and record that indent.
				// Mirrors src/yaml.ts:1121-1135.
				lineStandalone := true
				anchorIndent := 0
				for bi := ys.pos() - 1; bi >= 0 && ys.b(bi) != '\n' && ys.b(bi) != '\r'; bi-- {
					if ys.b(bi) != ' ' && ys.b(bi) != '\t' {
						lineStandalone = false
						break
					}
					anchorIndent++
				}

				// Consume the anchor name (and trailing spaces, but NOT the newline).
				skip := nameEnd
				for fwd.has(skip) && (fwd.b(skip) == ' ' || fwd.b(skip) == '\t') {
					skip++
				}
				// Skip comments after anchor.
				if fwd.has(skip) && fwd.b(skip) == '#' {
					for fwd.has(skip) && fwd.b(skip) != '\n' && fwd.b(skip) != '\r' {
						skip++
					}
				}
				advanceCol(pnt, fwd, skip)

				// If the anchor is standalone on its own line (followed by a
				// newline), consume the newline and leading spaces so no extra
				// IN token is emitted. Only consume when the next line has
				// content and its indent >= the anchor's indent, otherwise let
				// the normal indent handler manage the transition.
				// Mirrors src/yaml.ts:1187-1205.
				if lineStandalone && ys.rhas(pnt.SI) &&
					(ys.rb(pnt.SI) == '\r' || ys.rb(pnt.SI) == '\n') {
					nl := pnt.SI
					if ys.rb(nl) == '\r' {
						nl++
					}
					if ys.rhas(nl) && ys.rb(nl) == '\n' {
						nl++
					}
					spaces := 0
					for ys.rhas(nl+spaces) && ys.rb(nl+spaces) == ' ' {
						spaces++
					}
					if ys.rhas(nl + spaces) {
						nextCh := ys.rb(nl + spaces)
						if nextCh != '\n' && nextCh != '\r' && spaces >= anchorIndent {
							pnt.SI = nl + spaces
							pnt.CI = spaces
							pnt.RI++
						}
					}
				}

				continue // Re-loop to process what follows the anchor
			}

			// Non-specific tag: ! value
			if fwd.b(0) == '!' && fwd.has(1) && fwd.b(1) != '!' {
				if fwd.b(1) == ' ' {
					// Non-specific tag: ! value
					valStart := 2
					valEnd := valStart
					for fwd.has(valEnd) && fwd.b(valEnd) != '\n' && fwd.b(valEnd) != '\r' {
						valEnd++
					}
					rawVal := trimRight(fwd.sub(valStart, valEnd))
					tkn := lex.Token("#TX", TX, rawVal, fwd.sub(0, valEnd))
					advanceCol(pnt, fwd, valEnd)
					return tkn
				}
				// Local tag: !name value — skip the tag.
				tagEnd := 1
				for fwd.has(tagEnd) && fwd.b(tagEnd) != ' ' && fwd.b(tagEnd) != '\n' && fwd.b(tagEnd) != '\r' {
					tagEnd++
				}
				if fwd.has(tagEnd) && fwd.b(tagEnd) == ' ' {
					tagEnd++
				}
				advanceCol(pnt, fwd, tagEnd)
				// If tag is standalone, consume newline + spaces.
				if ys.rhas(pnt.SI) && (ys.rb(pnt.SI) == '\n' || ys.rb(pnt.SI) == '\r') {
					tagStandalone := true
					tagLineIndent := 0
					tbi := ys.pos() - tagEnd - 1
					for tbi >= 0 && ys.b(tbi) != '\n' && ys.b(tbi) != '\r' {
						if ys.b(tbi) != ' ' && ys.b(tbi) != '\t' {
							tagStandalone = false
							break
						}
						tagLineIndent++
						tbi--
					}
					_ = tagLineIndent
					if tagStandalone {
						nl := pnt.SI
						if ys.rhas(nl) && ys.rb(nl) == '\r' {
							nl++
						}
						if ys.rhas(nl) && ys.rb(nl) == '\n' {
							nl++
						}
						spaces := 0
						for ys.rhas(nl+spaces) && ys.rb(nl+spaces) == ' ' {
							spaces++
						}
						pnt.SI = nl + spaces
						pnt.CI = spaces
						pnt.RI++
					}
				}
				continue
			}

			// !!seq, !!map, !!omap, etc. structural tags — skip them.
			if fwd.b(0) == '!' && fwd.has(1) && fwd.b(1) == '!' &&
				structTagPrefixRe.MatchString(fwd.sub(0, structTagReach(fwd))) {
				skip := 2
				for fwd.has(skip) && fwd.b(skip) != ' ' && fwd.b(skip) != '\n' && fwd.b(skip) != '\r' {
					skip++
				}
				for fwd.has(skip) && fwd.b(skip) == ' ' {
					skip++
				}
				// If standalone, consume newline.
				tagIndent := 0
				tbi := ys.pos() - 1
				standalone := true
				for tbi >= 0 && ys.b(tbi) != '\n' && ys.b(tbi) != '\r' {
					if ys.b(tbi) != ' ' && ys.b(tbi) != '\t' {
						standalone = false
						break
					}
					tagIndent++
					tbi--
				}
				if standalone && fwd.has(skip) && (fwd.b(skip) == '\n' || fwd.b(skip) == '\r') {
					nl := skip
					if fwd.has(nl) && fwd.b(nl) == '\r' {
						nl++
					}
					if fwd.has(nl) && fwd.b(nl) == '\n' {
						nl++
					}
					spaces := 0
					for fwd.has(nl+spaces) && fwd.b(nl+spaces) == ' ' {
						spaces++
					}
					if spaces >= tagIndent {
						skip = nl + spaces
						pnt.SI += skip
						pnt.CI = spaces
						pnt.RI++
						continue
					}
				}
				advanceCol(pnt, fwd, skip)
				continue
			}

			// !!type tags (!!str, !!int, !!float, !!bool, !!null).
			if fwd.b(0) == '!' && fwd.has(1) && fwd.b(1) == '!' {
				preSI := pnt.SI
				if tkn := handleTypeTag(lex, pnt, ys, fwd, tagHandles, &pendingAnchors, declaredAnchors, anchors, flowState, TX, NR, VL, ST); tkn != nil {
					return tkn
				}
				// Tag followed by a newline was consumed with no token —
				// re-loop so the value on the next line (possibly an anchor
				// or another tag) is handled in this same match call
				// (mirrors TS `continue yamlMatchLoop`, src/yaml.ts:1381-1392).
				if pnt.SI == preSI {
					return passEnd() // safety: no progress, avoid infinite loop
				}
				continue
			}

			// Flow-context `?` explicit-key marker: emit #QM. Pair/elem rule
			// alts handle the marker. Block-context `?` falls through to
			// the heavyweight handleExplicitKey below.
			if fwd.b(0) == '?' && fwd.has(1) && (fwd.b(1) == ' ' || fwd.b(1) == '\t') {
				flowState.advance(ys, ys.pos())
				if flowState.depth > 0 {
					tkn := lex.Token("#QM", QM, tabnas.Undefined, "?")
					pnt.SI++
					pnt.CI++
					return tkn
				}
			}

			// Explicit key: ? key (block context)
			if fwd.b(0) == '?' && (!fwd.has(1) || fwd.b(1) == ' ' || fwd.b(1) == '\t' ||
				fwd.b(1) == '\n' || fwd.b(1) == '\r') {
				return handleExplicitKey(lex, pnt, ys, fwd, &pendingExplicitCL, &pendingTokens, TX, CL, VL, IN)
			}

			// Document markers: --- → #DS, ... → #DE.
			// Only at column 0 (start of line or start of source).
			if isDocMarker(fwd, 0) && atLineStart(ys, ys.pos()) {
				return handleDocMarker(lex, pnt, fwd, DS, DE)
			}

			// Directive line at column 0: emit #DR token. The stream rule
			// applies %TAG handles via the @apply-directive action.
			if fwd.b(0) == '%' && atLineStart(ys, ys.pos()) {
				pos := 0
				for fwd.has(pos) && fwd.b(pos) != '\n' && fwd.b(pos) != '\r' {
					pos++
				}
				directiveSrc := fwd.sub(0, pos)
				tkn := lex.Token("#DR", DR, directiveSrc, directiveSrc)
				advanceCol(pnt, fwd, pos)
				return tkn
			}

			// Non-specific tag after ---.
			if fwd.b(0) == '!' && fwd.has(1) && fwd.b(1) == ' ' {
				valStart := 2
				valEnd := valStart
				for fwd.has(valEnd) && fwd.b(valEnd) != '\n' && fwd.b(valEnd) != '\r' {
					valEnd++
				}
				rawVal := trimRight(fwd.sub(valStart, valEnd))
				tkn := lex.Token("#TX", TX, rawVal, fwd.sub(0, valEnd))
				advanceCol(pnt, fwd, valEnd)
				return tkn
			}

			// Anchor after --- fall-through.
			if fwd.b(0) == '&' {
				continue // Will be handled at top of loop
			}

			// YAML double-quoted string.
			if fwd.b(0) == '"' {
				return handleDoubleQuotedString(lex, pnt, fwd, ST)
			}

			// YAML single-quoted string.
			if fwd.b(0) == '\'' {
				return handleSingleQuotedString(lex, pnt, fwd, ST)
			}

			// Plain scalars starting with digits that contain colons (e.g. 20:03:20).
			// A sign before the digit counts too: `+190:20:30` is one plain
			// scalar (mirrors src/yaml.ts).
			// So does a dot before it: `.5 x` is one plain scalar, where the
			// number matcher took `.5` and the parse failed on the `x`.
			numLead := 0
			if fwd.b(0) == '+' || fwd.b(0) == '-' {
				numLead = 1
			}
			if (fwd.b(numLead) >= '0' && fwd.b(numLead) <= '9') ||
				(fwd.b(numLead) == '.' && fwd.b(numLead+1) >= '0' && fwd.b(numLead+1) <= '9') {
				if tkn := handleNumericColon(lex, pnt, ys, fwd, TX, &skipNumberMatch, flowState, core); tkn != nil {
					return tkn
				}
				if skipNumberMatch {
					return passEnd()
				}
			}

			// Element marker: - (followed by space/tab/newline/eof)
			if fwd.b(0) == '-' && (!fwd.has(1) || fwd.b(1) == ' ' || fwd.b(1) == '\t' ||
				fwd.b(1) == '\n' || fwd.b(1) == '\r') {
				tkn := lex.Token("#EL", EL, nil, "- ")
				pnt.SI++
				pnt.CI++
				if fwd.has(1) && (fwd.b(1) == ' ' || fwd.b(1) == '\t') {
					pnt.SI++
					pnt.CI++
				}
				return tkn
			}

			// YAML colon: ": ", ":\t", ":\n", ":" at end.
			isFlowColon := false
			if fwd.b(0) == ':' && fwd.has(1) && fwd.b(1) != ' ' && fwd.b(1) != '\t' &&
				fwd.b(1) != '\n' && fwd.b(1) != '\r' {
				// JSON-compatible flow colon: only when preceded by a quoted
				// string. Whitespace and line comments (`# ...` to the end of
				// a line, a `#` inside a quoted scalar being literal) between
				// are passed over, so e.g. `"foo" # c\n  :bar` recognizes the
				// closing quote: the last byte before the colon that is
				// neither, which the source keeps as the text goes by
				// (yamlSource.quoteBefore), however far back it is.
				isFlowColon = ys.quoteBefore(ys.pos())
			}
			if fwd.b(0) == ':' && (!fwd.has(1) || fwd.b(1) == ' ' || fwd.b(1) == '\t' ||
				fwd.b(1) == '\n' || fwd.b(1) == '\r' || isFlowColon) {
				tkn := lex.Token("#CL", CL, 1, ": ")
				pnt.SI++
				if fwd.has(1) && (fwd.b(1) == ' ' || fwd.b(1) == '\t') {
					pnt.CI += 2
				} else if fwd.has(1) && (fwd.b(1) == '\n' || fwd.b(1) == '\r') {
					// Don't consume newline.
				} else {
					pnt.CI++
				}
				return tkn
			}

			// Newline handling — YAML indentation is significant.
			if fwd.b(0) == '\n' || fwd.b(0) == '\r' {
				// Check if we're inside a flow collection (incremental scan).
				flowState.advance(ys, ys.pos())
				if flowState.depth > 0 {
					// Inside flow collection — consume whitespace.
					// Bump RI for each consumed newline so error positions stay accurate.
					pos := 0
					rows := 0
					// Index of the last consumed \n, for the column below.
					// Only \n is tracked, matching the TypeScript half — a
					// bare \r leaves the column advancing rather than
					// restarting there.
					lastNL := -1
					for fwd.has(pos) && (fwd.b(pos) == '\n' || fwd.b(pos) == '\r' ||
						fwd.b(pos) == ' ' || fwd.b(pos) == '\t') {
						if fwd.b(pos) == '\r' && fwd.has(pos+1) && fwd.b(pos+1) == '\n' {
							lastNL = pos + 1
							pos += 2
							rows++
							continue
						}
						if fwd.b(pos) == '\n' || fwd.b(pos) == '\r' {
							rows++
							if fwd.b(pos) == '\n' {
								lastNL = pos
							}
						}
						pos++
					}
					if fwd.has(pos) && fwd.b(pos) == '#' {
						for fwd.has(pos) && fwd.b(pos) != '\n' && fwd.b(pos) != '\r' {
							pos++
						}
					}
					pnt.SI += pos
					pnt.RI += rows
					// The column of the NEXT character, 1-based: characters
					// since the last newline. This was the constant 0 — not a
					// valid 1-based column at all, and TypeScript's comment
					// beside its own version says why that matters (a close
					// `]` at column 0 lexes as #BD rather than #CS).
					//
					// TypeScript computes `pos - lastNL`, so a newline
					// followed by three spaces puts the next token at column
					// 4. The constant put it at 1 whatever the indent:
					//
					//     [a,<LF> }        TS col 2   Go was 1
					//     [a,<LF>   }      TS col 4   Go was 1
					//
					// Counted in characters, like every other column here.
					if lastNL >= 0 {
						pnt.CI = utf8.RuneCountInString(fwd.sub(lastNL, pos))
					} else {
						pnt.CI += utf8.RuneCountInString(fwd.sub(0, pos))
					}
					continue
				}

				// Block context newline — emit #IN with indent level.
				pos := 0
				spaces := 0
				rows := 0
				for fwd.has(pos) {
					// `\r\n`, `\n`, or `\r` by itself: each is one line break
					// (YAML 1.2.2, 5.4).
					if fwd.b(pos) == '\r' && fwd.has(pos+1) && fwd.b(pos+1) == '\n' {
						pos += 2
						rows++
					} else if fwd.b(pos) == '\n' || fwd.b(pos) == '\r' {
						pos++
						rows++
					} else {
						break
					}
					spaces = 0
					for fwd.has(pos) && fwd.b(pos) == ' ' {
						pos++
						spaces++
					}
					// Comment-only line — skip.
					if fwd.has(pos) && fwd.b(pos) == '#' {
						for fwd.has(pos) && fwd.b(pos) != '\n' && fwd.b(pos) != '\r' {
							pos++
						}
						continue
					}
					// Tab-only line — skip.
					if fwd.has(pos) && fwd.b(pos) == '\t' {
						tp := pos
						for fwd.has(tp) && (fwd.b(tp) == ' ' || fwd.b(tp) == '\t') {
							tp++
						}
						if !fwd.has(tp) || fwd.b(tp) == '\n' || fwd.b(tp) == '\r' {
							pos = tp
							continue
						}
						// A comment after the tab is a comment-only line as
						// one after spaces is: white space before a comment
						// is tabs as well as spaces. It was once left for the
						// next matcher, and the parse failed on the tab.
						if fwd.b(tp) == '#' {
							for fwd.has(tp) && fwd.b(tp) != '\n' && fwd.b(tp) != '\r' {
								tp++
							}
							pos = tp
							continue
						}
						// A tab in the line's indentation, before block
						// structure (`a:` then a tab and `b: 1`).
						if blockStartAt(ys, ys.pos()+tp) {
							tsrc := fwd.sub(pos, tp)
							pnt.SI += pos
							ys.place(pnt)
							tkn := lex.Bad("yaml_tab_indent")
							tkn.Src = tsrc
							return tkn
						}
					}
					// Anchor-only line.
					if fwd.has(pos) && fwd.b(pos) == '&' {
						ae := pos + 1
						for fwd.has(ae) && fwd.b(ae) != ' ' && fwd.b(ae) != '\t' &&
							fwd.b(ae) != '\n' && fwd.b(ae) != '\r' {
							ae++
						}
						afterAnchor := ae
						for fwd.has(afterAnchor) && (fwd.b(afterAnchor) == ' ' || fwd.b(afterAnchor) == '\t') {
							afterAnchor++
						}
						if !fwd.has(afterAnchor) || fwd.b(afterAnchor) == '\n' ||
							fwd.b(afterAnchor) == '\r' || fwd.b(afterAnchor) == '#' {
							pendingAnchors = append(pendingAnchors, anchorInfo{name: fwd.sub(pos+1, ae), inline: false})
							ys.declare(declaredAnchors, fwd.sub(pos+1, ae))
							for fwd.has(afterAnchor) && fwd.b(afterAnchor) != '\n' && fwd.b(afterAnchor) != '\r' {
								afterAnchor++
							}
							pos = afterAnchor
							continue
						}
					}
				}

				// Consumed everything — emit ZZ.
				if !fwd.has(pos) {
					pnt.SI += pos
					ys.place(pnt)
					tkn := lex.Token("#ZZ", ZZ, tabnas.Undefined, "")
					return tkn
				}

				// Skip #IN when next line is a doc-frame marker (--- / ...)
				// or directive (%) — let the next call emit #DS / #DE / #DR.
				if spaces == 0 && (isDocMarker(fwd, pos) || fwd.b(pos) == '%') {
					pnt.SI += pos
					pnt.RI += rows
					pnt.CI = 1
					continue
				}

				// Skip #IN when next content is a quoted string at column 0 —
				// there's no block to indent into. A quoted KEY is different:
				// it continues (or closes back to) the root block mapping, so
				// it needs its #IN like a plain key does (tabnas/yaml#86). A
				// flow collection at column 0 takes its #IN as well. At a
				// document's root the grammar opens it below that indent, as
				// it opens one on the line after its key. Elsewhere there is
				// nothing it can be the value of, and the grammar refuses it.
				if spaces == 0 &&
					(fwd.b(pos) == '"' || fwd.b(pos) == '\'') && !quotedKeyAt(fwd, pos) {
					pnt.SI += pos
					pnt.RI += rows
					pnt.CI = 1
					continue
				}

				// Emit #IN with indent level.
				tkn := lex.Token("#IN", IN, spaces, fwd.sub(0, pos))
				pnt.SI += pos
				pnt.RI += rows
				pnt.CI = spaces + 1
				return tkn
			}

			break // End of yamlMatchLoop
		}

		return passEnd()
	}

	// Skip number matching when the yamlMatcher detected trailing text
	// after a digit-starting value (e.g. "64 characters, hexadecimal.").
	numberCheck := func(lex *tabnas.Lex) *tabnas.LexCheckResult {
		if skipNumberMatch {
			skipNumberMatch = false
			return &tabnas.LexCheckResult{Done: true}
		}
		return nil
	}

	// The lexer hooks go in THROUGH OPTIONS, as the TS plugin passes them
	// to tn.options(). SetOptions rebuilds the lexer config from options
	// and copies it over the live one, so a hook written onto the live
	// config was lost to the caller's next SetOptions, and without the
	// number and text checks ordinary block YAML stopped parsing (#81).
	//
	// - The YAML matcher, and `stream` as the start rule (replacing
	//   `val`) so the stream rule below consumes #DS / #DE / #DR
	//   doc-frame tokens.
	// - The text check, as Text.Check (TS text.check).
	// - The number check, as a config modifier rather than Number.Check:
	//   in this engine Number options without a Sep switch the `_` digit
	//   separator off, and `1_000` needs it. A modifier re-runs on every
	//   rebuild, so it survives a later SetOptions as an option does.
	j.SetOptions(tabnas.Options{
		Lex: &tabnas.LexOptions{Match: map[string]*tabnas.MatchSpec{
			"yaml": {Order: 500000, Make: func(_ *tabnas.LexConfig, _ *tabnas.Options) tabnas.LexMatcher {
				return yamlMatcher
			}},
		}},
		Rule: &tabnas.RuleOptions{Start: "stream"},
		Text: &tabnas.TextOptions{Check: textCheck},
		Property: &tabnas.PropertyOptions{ConfigModify: map[string]tabnas.ConfigModifier{
			"yaml-number-check": func(built *tabnas.LexConfig, _ *tabnas.Options) {
				built.NumberCheck = numberCheck
			},
		}},
		// This plugin's own error codes, with the templates and hints the
		// engine fills from the bad token. Each is declared in every runtime
		// and listed in tabnas.plugin.json.
		Error: map[string]string{
			"yaml_undefined_alias": "undefined alias: {src}",
			"yaml_recursive_alias": "recursive alias: {src}",
			"yaml_tab_indent":      "tab in indentation",
		},
		Hint: map[string]string{
			"yaml_undefined_alias": "\nThe alias {src} names no anchor that occurs before it in the document.\n" +
				"An anchor is written &name on the node it names, and an alias can only\n" +
				"name an anchor defined earlier.",
			"yaml_recursive_alias": "\nThe alias {src} names the anchor of a node it is inside, so the node\n" +
				"would hold itself. This parser gives a tree, which cannot. Anchor the\n" +
				"part that repeats, and name that from outside it.",
			"yaml_tab_indent": "\nA tab stands in this line's indentation, before a mapping key or a\n" +
				"sequence entry. YAML indents block structure with spaces alone, so the\n" +
				"line's depth cannot be read. Indent the line with spaces.",
		},
	})

	// Remove colon as a fixed token — YAML uses ": " (colon-space). Fixed
	// tokens are per-instance state that SetOptions carries forward.
	delete(cfg.FixedTokens, ":")
	cfg.SortFixedTokens()

	// ===== Grammar rules =====
	configureGrammarRules(j, IN, EL, KEY, CL, ZZ, CA, CS, CB, TX, ST, VL, NR, QM,
		anchors, &pendingAnchors, literalMergeKey, ys, &openAnchors)

	// ===== Stream rule: top-level YAML document collector =====
	// Replaces `val` as the parser's start rule. Consumes #DS / #DE / #DR
	// tokens emitted by yamlMatcher, pushes a fresh val for each document's
	// content, and accumulates results. Final shape:
	//   - 0 docs (empty source) → nil
	//   - 1 doc                  → the single value
	//   - >1 docs                → []any
	// When wantMeta is true, the final result is wrapped as *MetaResult.
	ensureCurMeta := func() {
		if streamCurMeta == nil {
			streamCurMeta = &DocMeta{Directives: []string{}}
		}
	}
	flushCurMeta := func(ended bool) {
		ensureCurMeta()
		if ended {
			streamCurMeta.Ended = true
		}
		streamMeta = append(streamMeta, streamCurMeta)
		streamCurMeta = nil
	}
	// The document is read through childNode: a top-level implicit list
	// (`"a" "b"`) rotates the pushed `val` into a `list`, which hands the
	// val every element when it closes.
	pushChildDoc := func(r *tabnas.Rule) {
		if node := childNode(r); !tabnas.IsUndefined(node) {
			streamDocs = append(streamDocs, node)
		} else {
			streamDocs = append(streamDocs, nil)
		}
	}
	accumChildDoc := func(r *tabnas.Rule, _ *tabnas.Context) {
		pushChildDoc(r)
		// The matched close-phase token tells us if this doc ended with `...`.
		ended := r.C0 != nil && r.C0.Tin == DE
		flushCurMeta(ended)
	}
	finalizeStream := func(r *tabnas.Rule, ctx *tabnas.Context) {
		if node := childNode(r); !tabnas.IsUndefined(node) {
			streamDocs = append(streamDocs, node)
			flushCurMeta(false)
		} else if streamCurMeta != nil {
			// The final document was explicitly opened (a `---` / `%TAG`
			// directive started a doc, recorded in streamCurMeta) but its
			// value coalesced to undefined — a bare `---` at end-of-stream,
			// or a trailing empty doc in `---\n---\n---`. jsonic's val-close
			// treats a deliberate @val-set-null as undefined, so the empty
			// doc's null is lost here; restore it the same way accumChildDoc
			// forces a null for the non-final empty docs.
			// Without an open doc (empty or comment-only source) streamCurMeta
			// stays nil and the stream correctly finalizes to nil/undefined.
			streamDocs = append(streamDocs, nil)
			flushCurMeta(false)
		}
		var content any
		switch len(streamDocs) {
		case 0:
			content = nil
		case 1:
			content = streamDocs[0]
		default:
			content = append([]any(nil), streamDocs...)
		}
		var result any = content
		if wantMeta {
			var meta any
			switch len(streamMeta) {
			case 0:
				meta = nil
			case 1:
				meta = streamMeta[0]
			default:
				meta = append([]*DocMeta(nil), streamMeta...)
			}
			result = &MetaResult{Meta: meta, Content: content}
		}
		r.Node = result
		// Rotation via `r: stream` creates a chain; ctx.Root is the
		// original stream the parser hands back.
		if ctx.Root != nil {
			ctx.Root.Node = result
		}
		// Reset for any subsequent parse on the same plugin instance.
		streamDocs = nil
		streamMeta = nil
		streamCurMeta = nil
	}
	applyDirective := func(r *tabnas.Rule, _ *tabnas.Context) {
		src := r.O0.Src
		if src == "" {
			if s, ok := r.O0.Val.(string); ok {
				src = s
			}
		}
		if m := yamlTagDirectiveRe.FindStringSubmatch(src); m != nil {
			tagHandles[m[1]] = m[2]
		}
		ensureCurMeta()
		streamCurMeta.Directives = append(streamCurMeta.Directives, src)
	}
	markExplicit := func(_ *tabnas.Rule, _ *tabnas.Context) {
		ensureCurMeta()
		streamCurMeta.Explicit = true
	}

	j.Rule("stream", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddOpen(
			// Consume directive line; rotate to stream to look for the next token.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DR}}, A: applyDirective, R: "stream", G: "yaml"},
			// Explicit doc start: push val for the document content.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DS}}, A: markExplicit, P: "val", G: "yaml"},
			// `...` with no document open: it terminates nothing, so it does
			// NOT produce a document. Consume it and look for the next one.
			// (YAML 1.2 9.1.2; yaml-test-suite HWV9 / QT73 / M7A3, where a
			// stray or comment-only `...` region yields no document at all.)
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DE}}, R: "stream", G: "yaml"},
			// Empty source: end immediately.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{ZZ}}, B: 1, G: "yaml"},
			// Implicit first doc.
			&tabnas.AltSpec{P: "val", G: "yaml"},
		)
		rs.AddClose(
			// End of input: accumulate last doc, finalize result shape.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{ZZ}}, A: finalizeStream, G: "yaml"},
			// Directive between docs.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DR}},
				A: func(r *tabnas.Rule, ctx *tabnas.Context) {
					accumChildDoc(r, ctx)
					applyDirective(r, ctx)
				},
				R: "stream", G: "yaml"},
			// ... terminator: accumulate, look for next doc.
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DE}}, A: accumChildDoc, R: "stream", G: "yaml"},
			// --- start of next doc (back up so stream.open consumes it).
			&tabnas.AltSpec{S: [][]tabnas.Tin{{DS}}, B: 1, A: accumChildDoc, R: "stream", G: "yaml"},
		)
	})

	return nil
}

// jsonText is v as JSON spells it, for a message that quotes an option.
func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// isWordByte reports whether b is an ASCII letter or digit (used for the
// apostrophe-in-word check throughout flow preprocessing).
func isWordByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// handleBlockScalar processes | and > block scalar indicators.
func handleBlockScalar(lex *tabnas.Lex, pnt *tabnas.Point, ys *yamlSource, fwd fwdText, ch byte) *tabnas.LexCheckResult {
	fold := ch == '>'
	chomp := "clip"
	explicitIndent := 0
	idx := 1

	// Parse chomping and indent indicators.
	for pi := 0; pi < 2 && fwd.has(idx); pi++ {
		if fwd.b(idx) == '+' {
			chomp = "keep"
			idx++
		} else if fwd.b(idx) == '-' {
			chomp = "strip"
			idx++
		} else if fwd.b(idx) >= '1' && fwd.b(idx) <= '9' {
			explicitIndent = int(fwd.b(idx) - '0')
			idx++
		}
	}

	// Skip trailing spaces and comments.
	for fwd.has(idx) && fwd.b(idx) == ' ' {
		idx++
	}
	if fwd.has(idx) && fwd.b(idx) == '#' {
		for fwd.has(idx) && fwd.b(idx) != '\n' && fwd.b(idx) != '\r' {
			idx++
		}
	}

	// Must be followed by newline or eof.
	if fwd.has(idx) && fwd.b(idx) != '\n' && fwd.b(idx) != '\r' {
		return nil // Not a block scalar.
	}

	// Skip the indicator line's newline.
	if fwd.has(idx) && fwd.b(idx) == '\r' {
		idx++
	}
	if fwd.has(idx) && fwd.b(idx) == '\n' {
		idx++
	}

	// Determine block indent.
	blockIndent := 0
	if explicitIndent == 0 {
		// Auto-detect from first content line.
		tempIdx := idx
		for fwd.has(tempIdx) {
			lineSpaces := 0
			for fwd.has(tempIdx+lineSpaces) && fwd.b(tempIdx+lineSpaces) == ' ' {
				lineSpaces++
			}
			afterSpaces := tempIdx + lineSpaces
			if !fwd.has(afterSpaces) || fwd.b(afterSpaces) == '\n' || fwd.b(afterSpaces) == '\r' {
				tempIdx = afterSpaces
				if fwd.has(tempIdx) && fwd.b(tempIdx) == '\r' {
					tempIdx++
				}
				if fwd.has(tempIdx) && fwd.b(tempIdx) == '\n' {
					tempIdx++
				}
				continue
			}
			blockIndent = lineSpaces
			break
		}
	}

	// Determine containing indent.
	containingIndent := 0
	isDocStart := false
	isDocRoot := false
	// Walk back from the indicator to the start of its own line. Start at
	// the indicator, not the one before it: when the indicator IS the first
	// character of its line, the one before is the preceding newline and the scan would land on
	// the PREVIOUS line, mis-reading both containingIndent and the --- check.
	here := ys.pos()
	li := ys.lineStart(here)
	if li == 0 && ys.bomAtStart() {
		li = len(bomText)
	}
	lineStart := li
	for li < here && ys.b(li) == ' ' {
		containingIndent++
		li++
	}
	if ys.has(lineStart+2) && ys.b(lineStart) == '-' && ys.b(lineStart+1) == '-' && ys.b(lineStart+2) == '-' {
		isDocStart = true
	}
	// The indicator is the first thing on a column-0 line, so nothing can
	// enclose it — it can only be a document's root node. YAML gives the root
	// node parent indent -1, so content at column 0 is "more indented" and the
	// block is not empty. (yaml-test-suite M7A3: a bare `|` document whose
	// content starts at column 0.)
	isDocRoot = containingIndent == 0 && li == here

	// Apply explicit indent.
	if explicitIndent > 0 {
		hasColonOnLine := false
		for ci := lineStart + containingIndent; ci < here; ci++ {
			if ys.b(ci) == ':' && ys.has(ci+1) && (ys.b(ci+1) == ' ' || ys.b(ci+1) == '\t') {
				hasColonOnLine = true
				break
			}
		}
		keyCol := containingIndent
		if hasColonOnLine {
			scanI := lineStart + containingIndent
			for scanI < here && ys.b(scanI) == '-' &&
				ys.has(scanI+1) && (ys.b(scanI+1) == ' ' || ys.b(scanI+1) == '\t') {
				keyCol += 2
				scanI += 2
				for scanI < here && ys.b(scanI) == ' ' {
					keyCol++
					scanI++
				}
			}
			blockIndent = keyCol + explicitIndent
		} else {
			parentIndent := 0
			searchI := lineStart - 1
			if searchI > 0 {
				if ys.b(searchI) == '\n' {
					searchI--
				}
				if searchI > 0 && ys.b(searchI) == '\r' {
					searchI--
				}
				prevLineEnd := searchI + 1
				for searchI > 0 && ys.b(searchI-1) != '\n' && ys.b(searchI-1) != '\r' {
					searchI--
				}
				prevLineStart := searchI
				for ci := prevLineStart; ci < prevLineEnd; ci++ {
					if ys.b(ci) == ':' && (ci+1 >= prevLineEnd || ys.b(ci+1) == ' ' ||
						ys.b(ci+1) == '\t' || ys.b(ci+1) == '\n' || ys.b(ci+1) == '\r') {
						parentIndent = 0
						pi := prevLineStart
						for pi < prevLineEnd && ys.b(pi) == ' ' {
							parentIndent++
							pi++
						}
						break
					}
				}
			}
			blockIndent = parentIndent + explicitIndent
			containingIndent = parentIndent
		}
	}

	if blockIndent <= containingIndent && !isDocStart && !isDocRoot && fwd.has(idx) {
		// Content is not indented enough — empty block scalar.
		var val string
		if chomp == "keep" {
			blankCount := 0
			bi := idx
			for fwd.has(bi) {
				if fwd.b(bi) == '\n' {
					blankCount++
					bi++
				} else if fwd.b(bi) == '\r' {
					bi++
					if fwd.has(bi) && fwd.b(bi) == '\n' {
						bi++
					}
					blankCount++
				} else {
					break
				}
			}
			if blankCount > 0 {
				val = strings.Repeat("\n", blankCount)
			} else {
				val = "\n"
			}
			idx = bi
		} else {
			val = ""
		}
		tkn := lex.Token("#TX", tabnas.TinTX, val, fwd.sub(0, idx))
		pnt.SI += idx
		pnt.RI++
		pnt.CI = 0
		return &tabnas.LexCheckResult{Done: true, Token: tkn}
	}

	// Collect indented lines.
	var lines []string
	pos := idx
	rows := 1
	lastNewlinePos := idx
	for fwd.has(pos) {
		lineIndent := 0
		for fwd.has(pos+lineIndent) && fwd.b(pos+lineIndent) == ' ' {
			lineIndent++
		}
		afterSpaces := pos + lineIndent
		// Indentation the source ends in is not a line: no line break ends
		// it, so it is nothing a keep indicator keeps. Counted as an empty
		// line, `|+` gave one line break too many for a text that ends in
		// its indentation.
		if !fwd.has(afterSpaces) && lineIndent <= blockIndent {
			pos = afterSpaces
			break
		}
		if !fwd.has(afterSpaces) || fwd.b(afterSpaces) == '\n' || fwd.b(afterSpaces) == '\r' {
			if lineIndent > blockIndent {
				lines = append(lines, fwd.sub(pos+blockIndent, afterSpaces))
			} else {
				lines = append(lines, "")
			}
			lastNewlinePos = afterSpaces
			pos = afterSpaces
			if fwd.has(pos) && fwd.b(pos) == '\r' {
				pos++
			}
			if fwd.has(pos) && fwd.b(pos) == '\n' {
				pos++
			}
			rows++
			continue
		}
		if lineIndent < blockIndent {
			break
		}
		// The one marker test of the four that takes NO tab after the
		// marker: `---<TAB>` stays inside the scalar (src/yaml.ts:576).
		if lineIndent == 0 && isDocMarkerNoTab(fwd, pos) {
			break
		}
		lineStartPos := pos + blockIndent
		lineEnd := lineStartPos
		for fwd.has(lineEnd) && fwd.b(lineEnd) != '\n' && fwd.b(lineEnd) != '\r' {
			lineEnd++
		}
		lines = append(lines, fwd.sub(lineStartPos, lineEnd))
		lastNewlinePos = lineEnd
		pos = lineEnd
		if fwd.has(pos) && fwd.b(pos) == '\r' {
			pos++
		}
		if fwd.has(pos) && fwd.b(pos) == '\n' {
			pos++
		}
		rows++
	}

	// Build scalar value.
	var val string
	if fold {
		val = foldLines(lines)
	} else {
		val = strings.Join(lines, "\n")
	}

	// Apply chomping.
	if len(lines) == 0 {
		val = ""
	} else if chomp == "strip" {
		val = strings.TrimRight(val, "\n")
	} else if chomp == "clip" {
		val = strings.TrimRight(val, "\n") + "\n"
	} else {
		// keep
		val = val + "\n"
	}

	// Don't consume final newline if more content follows.
	endPos := pos
	endRows := rows
	if fwd.has(pos) && pos > lastNewlinePos {
		ni := pos
		nextLineIndent := 0
		for fwd.has(ni) && fwd.b(ni) == ' ' {
			nextLineIndent++
			ni++
		}
		// Three marker characters and nothing about what follows them,
		// as the canonical tests here (src/yaml.ts:674).
		isNextDocMarker := nextLineIndent == 0 && isDocMarkerRun(fwd, ni)
		if !isNextDocMarker {
			endPos = lastNewlinePos
			endRows = rows - 1
		}
	}

	tkn := lex.Token("#TX", tabnas.TinTX, val, fwd.sub(0, endPos))
	pnt.SI += endPos
	pnt.RI += endRows
	pnt.CI = 0
	return &tabnas.LexCheckResult{Done: true, Token: tkn}
}

// foldLines implements YAML folded scalar line joining.
func foldLines(lines []string) string {
	var result strings.Builder
	prevWasNormal := false
	// The last line written was more indented, and its line break is not
	// written yet. It is a line break in the value, never folded, but it is
	// written when the next line is, so that a more-indented line that ends
	// the scalar leaves the value without one, as a normal line does:
	// chomping then adds the one line break both end with. Written at once,
	// `>+` kept two line breaks after such a line where the text has one.
	prevWasMore := false
	pendingEmptyCount := 0

	for _, line := range lines {
		isMore := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		isEmpty := line == ""

		if isEmpty {
			pendingEmptyCount++
			continue
		}
		if prevWasMore {
			result.WriteByte('\n')
			prevWasMore = false
		}
		if isMore {
			if prevWasNormal && result.Len() > 0 {
				result.WriteByte('\n')
			}
			for ei := 0; ei < pendingEmptyCount; ei++ {
				result.WriteByte('\n')
			}
			pendingEmptyCount = 0
			if result.Len() > 0 {
				s := result.String()
				if s[len(s)-1] != '\n' {
					result.WriteByte('\n')
				}
			}
			result.WriteString(line)
			prevWasNormal = false
			prevWasMore = true
		} else {
			if pendingEmptyCount > 0 {
				if prevWasNormal && result.Len() > 0 {
					result.WriteByte('\n')
					for ei := 1; ei < pendingEmptyCount; ei++ {
						result.WriteByte('\n')
					}
				} else {
					for ei := 0; ei < pendingEmptyCount; ei++ {
						result.WriteByte('\n')
					}
				}
				pendingEmptyCount = 0
			}
			if prevWasNormal && result.Len() > 0 {
				s := result.String()
				if s[len(s)-1] != '\n' {
					result.WriteByte(' ')
				}
			}
			result.WriteString(line)
			prevWasNormal = true
		}
	}
	for ei := 0; ei < pendingEmptyCount; ei++ {
		result.WriteByte('\n')
	}
	return result.String()
}

// handleTagInTextCheck processes !!type tags encountered in the text check callback.
func handleTagInTextCheck(lex *tabnas.Lex, pnt *tabnas.Point, fwd fwdText, tagHandles map[string]string) *tabnas.LexCheckResult {
	tagEnd := 2
	for fwd.has(tagEnd) && fwd.b(tagEnd) != ' ' && fwd.b(tagEnd) != '\n' && fwd.b(tagEnd) != '\r' {
		tagEnd++
	}
	tag := fwd.sub(2, tagEnd)
	if tag == "seq" || tag == "map" {
		return nil // Let yamlMatcher handle.
	}
	valStart := tagEnd
	if fwd.has(valStart) && fwd.b(valStart) == ' ' {
		valStart++
	}
	rawVal := ""
	valEnd := valStart
	if fwd.has(valStart) && (fwd.b(valStart) == '"' || fwd.b(valStart) == '\'') {
		q := fwd.b(valStart)
		valEnd = valStart + 1
		for fwd.has(valEnd) && fwd.b(valEnd) != q {
			if fwd.b(valEnd) == '\\' && q == '"' {
				valEnd++
			}
			valEnd++
		}
		if fwd.has(valEnd) && fwd.b(valEnd) == q {
			valEnd++
		}
		rawVal = jsSubstringLessOneUnit(fwd.upTo(valEnd+utf8.UTFMax), valStart+1, valEnd)
	} else {
		// A `#` straight after the tag's space starts a comment.
		for fwd.has(valEnd) && fwd.b(valEnd) != '\n' && fwd.b(valEnd) != '\r' {
			if valEnd == valStart && fwd.b(valEnd) == '#' && valStart > 0 &&
				(fwd.b(valStart-1) == ' ' || fwd.b(valStart-1) == '\t') {
				break
			}
			if fwd.b(valEnd) == ':' && (!fwd.has(valEnd+1) || fwd.b(valEnd+1) == ' ' ||
				fwd.b(valEnd+1) == '\n' || fwd.b(valEnd+1) == '\r') {
				break
			}
			if fwd.b(valEnd) == ' ' && fwd.has(valEnd+1) && fwd.b(valEnd+1) == '#' {
				break
			}
			valEnd++
		}
		rawVal = trimRight(fwd.sub(valStart, valEnd))
	}

	result := applyTagConversion(tag, rawVal, tagHandles)
	tknTin := tabnas.TinTX
	switch result.(type) {
	case float64:
		tknTin = tabnas.TinNR
	case bool, nil:
		tknTin = tabnas.TinVL
	}
	if result == nil {
		tknTin = tabnas.TinVL
	}

	tkn := lex.Token(tinToName(tknTin), tknTin, result, fwd.sub(0, valEnd))
	advanceCol(pnt, fwd, valEnd)
	return &tabnas.LexCheckResult{Done: true, Token: tkn}
}

// plainScalar is the plain scalar plainScalarAt reads: its text, with its
// lines folded, how many bytes it takes, and how many line breaks are
// among them.
type plainScalar struct {
	text     string
	consumed int
	rows     int
}

// handlePlainScalar processes YAML plain scalar values with multiline
// continuation, the scalar read by plainScalarAt from the cursor. Under the
// core schema (core) a plain scalar resolves as that schema says alone.
func handlePlainScalar(lex *tabnas.Lex, pnt *tabnas.Point, ys *yamlSource, fwd fwdText, flowState *flowScanState, core bool) *tabnas.LexCheckResult {
	plain := plainScalarAt(ys, ys.pos(), flowState)
	text := plain.text
	totalConsumed := plain.consumed
	rows := plain.rows
	if len(text) == 0 {
		return nil
	}

	// Check if this is a YAML value keyword.
	if val, ok := isYamlValue(text, core); ok {
		tkn := lex.Token("#VL", tabnas.TinVL, val, text)
		advanceColText(pnt, text)
		return &tabnas.LexCheckResult{Done: true, Token: tkn}
	}

	// Check if it's a number: under the core schema one of its number
	// forms, and otherwise whatever JavaScript reads as a number.
	num, isNum := 0.0, false
	if core {
		num, isNum = coreNumber(text)
	} else {
		num, isNum = parseYamlNumber(text)
	}
	if isNum {
		tkn := lex.Token("#NR", tabnas.TinNR, num, text)
		advanceColText(pnt, text)
		return &tabnas.LexCheckResult{Done: true, Token: tkn}
	}

	// Plain text. The cursor past it is placed by its offset.
	tkn := lex.Token("#TX", tabnas.TinTX, text, fwd.sub(0, totalConsumed))
	pnt.RI += rows
	advanceCol(pnt, fwd, totalConsumed)
	return &tabnas.LexCheckResult{Done: true, Token: tkn}
}

// plainScalarAt reads the plain scalar that starts at source position
// here: its text, with its lines folded as YAML folds a plain scalar's,
// how many bytes it takes, and how many line breaks are among them. It
// ends at a `: `, at a ` #`, in a flow collection at `,` `]` `}`, or before
// a line that does not continue it. The text check reads every plain
// scalar through this, and the matcher asks it whether a scalar that
// starts as a number runs on to the next line. Mirrors plainScalarAt in
// src/yaml.ts.
func plainScalarAt(ys *yamlSource, here int, flowState *flowScanState) plainScalar {
	fwd := ys.fwdAt(here)
	// Detect flow context (incremental scan, see flowScanState).
	flowState.advance(ys, here)
	inFlowCtx := flowState.depth > 0

	// Find current line indent.
	lineStartPos := ys.lineStart(here)
	if lineStartPos == 0 && ys.bomAtStart() {
		lineStartPos = len(bomText)
	}
	currentLineIndent := 0
	ci := lineStartPos
	for ci < here && ys.b(ci) == ' ' {
		currentLineIndent++
		ci++
	}

	// Check if text is preceded by ": " on the same line.
	isMapValue := false
	ci = here - 1
	for ci >= lineStartPos && (ys.b(ci) == ' ' || ys.b(ci) == '\t') {
		ci--
	}
	if ci >= lineStartPos && ys.b(ci) == ':' {
		isMapValue = true
	}

	// A sequence entry's scalar (`- text`): the column of the `-` it
	// follows, the nearest when several lead the line (`- - text`).
	entryIn := -1
	ci = here - 1
	for ci >= lineStartPos && (ys.b(ci) == ' ' || ys.b(ci) == '\t') {
		ci--
	}
	if ci >= lineStartPos && ci < here-1 && ys.b(ci) == '-' &&
		(ci == lineStartPos || ys.b(ci-1) == ' ' || ys.b(ci-1) == '\t') {
		entryIn = utf8.RuneCountInString(ys.sub(lineStartPos, ci))
	}

	// The minimum indent for continuation lines. For map values:
	// continuation requires indent > the colon's line indent. For a
	// sequence entry's scalar: indent > its `-`, so that a line at the
	// sequence's own indent, or an enclosing one's, is the next entry and
	// never more of this scalar (`- - x` then `- - y`). For standalone
	// scalars, indent >= the current line's.
	minContinuationIndent := currentLineIndent
	if isMapValue {
		minContinuationIndent = currentLineIndent + 1
	} else if entryIn >= 0 {
		minContinuationIndent = entryIn + 1
	}

	// Scan first line.
	text := ""
	i := 0
	totalConsumed := 0
	rows := 0

	scanLine := func() string {
		start := i
		for fwd.has(i) {
			c := fwd.b(i)
			if c == '\n' || c == '\r' {
				break
			}
			if c == ':' && (!fwd.has(i+1) || fwd.b(i+1) == ' ' || fwd.b(i+1) == '\t' ||
				fwd.b(i+1) == '\n' || fwd.b(i+1) == '\r') {
				break
			}
			if (c == ' ' || c == '\t') && fwd.has(i+1) && fwd.b(i+1) == '#' {
				break
			}
			if inFlowCtx && (c == ']' || c == '}') {
				break
			}
			if c == ',' && inFlowCtx {
				break
			}
			i++
		}
		return trimRight(fwd.sub(start, i))
	}

	text = scanLine()
	totalConsumed = i
	// The lines the scalar goes on over are added to a byte slice: a string
	// added to a line at a time costs a copy of all it holds for each one.
	var folded []byte

	// Check for continuation lines (multiline plain scalars).
	for fwd.has(i) && (fwd.b(i) == '\n' || fwd.b(i) == '\r') {
		nlPos := i
		blankLines := 0
		for fwd.has(i) && (fwd.b(i) == '\n' || fwd.b(i) == '\r') {
			if fwd.b(i) == '\r' {
				i++
			}
			if fwd.has(i) && fwd.b(i) == '\n' {
				i++
			}
			li := 0
			for fwd.has(i+li) && (fwd.b(i+li) == ' ' || fwd.b(i+li) == '\t') {
				li++
			}
			if !fwd.has(i+li) || fwd.b(i+li) == '\n' || fwd.b(i+li) == '\r' {
				blankLines++
				i += li
				continue
			}
			break
		}
		lineIndent := 0
		for fwd.has(i) && (fwd.b(i) == ' ' || fwd.b(i) == '\t') {
			lineIndent++
			i++
		}

		isNextDocMarker := lineIndent == 0 && fwd.has(i) && isDocMarker(fwd, i)
		isSeqMarker := false
		if fwd.has(i) && fwd.b(i) == '-' && (!fwd.has(i+1) || fwd.b(i+1) == ' ' ||
			fwd.b(i+1) == '\t' || fwd.b(i+1) == '\n' || fwd.b(i+1) == '\r') {
			seqIndent := -1
			si := here - 1
			for si >= lineStartPos {
				if ys.b(si) == '-' && (ys.has(si+1) && (ys.b(si+1) == ' ' || ys.b(si+1) == '\t')) {
					seqIndent = si - lineStartPos
					break
				}
				si--
			}
			isSeqMarker = (seqIndent >= 0 && lineIndent == seqIndent) ||
				(seqIndent < 0 && lineIndent <= currentLineIndent)
		}

		canContinue := false
		if inFlowCtx {
			canContinue = fwd.has(i) && fwd.b(i) != '\n' && fwd.b(i) != '\r' &&
				fwd.b(i) != '#' && fwd.b(i) != '{' && fwd.b(i) != '}' &&
				fwd.b(i) != '[' && fwd.b(i) != ']'
		} else {
			canContinue = lineIndent >= minContinuationIndent && fwd.has(i) &&
				fwd.b(i) != '\n' && fwd.b(i) != '\r' && fwd.b(i) != '#' &&
				!isNextDocMarker && !isSeqMarker
		}

		if canContinue {
			// Check if continuation line is a key-value pair.
			isKV := false
			peekJ := i
			for fwd.has(peekJ) && fwd.b(peekJ) != '\n' && fwd.b(peekJ) != '\r' {
				if fwd.b(peekJ) == ':' && (!fwd.has(peekJ+1) || fwd.b(peekJ+1) == ' ' ||
					fwd.b(peekJ+1) == '\t' || fwd.b(peekJ+1) == '\n' || fwd.b(peekJ+1) == '\r') {
					isKV = true
					break
				}
				if fwd.b(peekJ) == '}' || fwd.b(peekJ) == ']' || fwd.b(peekJ) == ',' {
					break
				}
				peekJ++
			}
			if !isKV || inFlowCtx {
				contLine := scanLine()
				if len(contLine) > 0 {
					if folded == nil {
						folded = append(folded, text...)
					}
					if blankLines > 0 {
						for b := 0; b < blankLines; b++ {
							folded = append(folded, '\n')
						}
					} else {
						folded = append(folded, ' ')
					}
					folded = append(folded, contLine...)
					totalConsumed = i
					rows++
					continue
				}
			}
		}
		i = nlPos
		break
	}

	if folded != nil {
		text = string(folded)
	}
	return plainScalar{text: trimRight(text), consumed: totalConsumed, rows: rows}
}

// handleTypeTag processes !!type tags (!!str, !!int, !!float, etc.).
func handleTypeTag(lex *tabnas.Lex, pnt *tabnas.Point, ys *yamlSource, fwd fwdText,
	tagHandles map[string]string, pendingAnchors *[]anchorInfo, declaredAnchors map[string]bool,
	anchors map[string]any, flowState *flowScanState, TX, NR, VL, ST tabnas.Tin) *tabnas.Token {

	tagEnd := 2
	for fwd.has(tagEnd) && fwd.b(tagEnd) != ' ' && fwd.b(tagEnd) != '\n' &&
		fwd.b(tagEnd) != '\r' && fwd.b(tagEnd) != ',' &&
		fwd.b(tagEnd) != '}' && fwd.b(tagEnd) != ']' && fwd.b(tagEnd) != ':' {
		tagEnd++
	}
	tag := fwd.sub(2, tagEnd)
	valStart := tagEnd
	if fwd.has(valStart) && fwd.b(valStart) == ' ' {
		valStart++
	}
	valEnd := valStart

	// Skip anchor before value.
	tagAnchorName := ""
	if fwd.has(valStart) && fwd.b(valStart) == '&' {
		anchorEnd := valStart + 1
		for fwd.has(anchorEnd) && fwd.b(anchorEnd) != ' ' && fwd.b(anchorEnd) != '\n' && fwd.b(anchorEnd) != '\r' {
			anchorEnd++
		}
		tagAnchorName = fwd.sub(valStart+1, anchorEnd)
		*pendingAnchors = append(*pendingAnchors, anchorInfo{name: tagAnchorName, inline: true})
		ys.declare(declaredAnchors, tagAnchorName)
		if fwd.has(anchorEnd) && fwd.b(anchorEnd) == ' ' {
			anchorEnd++
		}
		valStart = anchorEnd
		valEnd = valStart
	}

	// A tag that ends its line. Its node is the next line's when that line
	// is indented past this one, or, for a tag that stands first on its
	// line, at least as far: the value below a key, a sequence entry's, a
	// document's root. Otherwise the tagged node is empty, and the line
	// break stays for the indent token: `a: !!str` then `b: 1` is two
	// members, where the break was once skipped and `b` read as the value
	// of `a`. The line break is one or two characters (`\r\n`), and a tag
	// that ends the source has no next line: its node is empty too.
	var nextPlain *plainScalar
	tagNl := valStart
	if fwd.b(tagNl) == '\r' {
		tagNl++
	}
	if fwd.b(tagNl) == '\n' {
		tagNl++
	}
	if tagNl > valStart && fwd.has(tagNl) {
		nextIn := 0
		for fwd.b(tagNl+nextIn) == ' ' {
			nextIn++
		}
		ncHas := fwd.has(tagNl + nextIn)
		nc := fwd.b(tagNl + nextIn)
		blankNext := !ncHas || nc == '\n' || nc == '\r' || nc == '#' || nc == '\t'
		here := ys.pos()
		ls := ys.lineStart(here)
		if ls == 0 && ys.bomAtStart() {
			ls = len(bomText)
		}
		lineIn := 0
		for ls+lineIn < here && ys.b(ls+lineIn) == ' ' {
			lineIn++
		}
		// The tag stands first on its line when only its line's
		// indentation, a document marker (`--- `) and its node's other
		// properties come before it.
		lq := ls + lineIn
		if lineIn == 0 && ys.prefixAt(lq, "---") && (ys.b(lq+3) == ' ' || ys.b(lq+3) == '\t') {
			lq += 3
			for lq < here && (ys.b(lq) == ' ' || ys.b(lq) == '\t') {
				lq++
			}
		}
		for lq < here && (ys.b(lq) == '&' || ys.b(lq) == '!') {
			for lq < here && ys.b(lq) != ' ' && ys.b(lq) != '\t' {
				lq++
			}
			for lq < here && (ys.b(lq) == ' ' || ys.b(lq) == '\t') {
				lq++
			}
		}
		firstOnLine := lq == here
		deeper := nextIn > lineIn
		if firstOnLine {
			deeper = nextIn >= lineIn
		}
		if blankNext || deeper {
			scalarNext := !blankNext && strings.IndexByte("[{&!*|>", nc) < 0 &&
				!blockStartAt(ys, here+tagNl+nextIn)
			if scalarNext {
				// A scalar on the next line is the tag's value. Left to the
				// next lex cycle, the tag did not apply to it, and a plain
				// one kept its line's indentation. A quoted one is read
				// below as one on the tag's own line is, and a plain one
				// whole, with the lines that continue it. The scan reads
				// ahead of the cursor with a copy of the flow scan's state,
				// which goes on only from where the cursor stands.
				valStart = tagNl + nextIn
				valEnd = valStart
				if nc != '"' && nc != '\'' {
					ahead := *flowState
					p := plainScalarAt(ys, here+valStart, &ahead)
					nextPlain = &p
				}
			} else {
				// A collection, more properties, or nothing yet: skip the
				// tag alone, and let the next lex cycle read the line break
				// as the indent it is, and then the value on the following
				// line. With the line break skipped as well, a mapping there
				// lost its indent, and its first key kept the line's
				// leading spaces.
				pnt.SI += valStart
				return nil
			}
		}
	}

	// Check for quoted value.
	if fwd.has(valStart) && (fwd.b(valStart) == '"' || fwd.b(valStart) == '\'') {
		q := fwd.b(valStart)
		valEnd = valStart + 1
		for fwd.has(valEnd) && fwd.b(valEnd) != q {
			if fwd.b(valEnd) == '\\' && q == '"' {
				valEnd++
			}
			valEnd++
		}
		if fwd.has(valEnd) && fwd.b(valEnd) == q {
			valEnd++
		}
		rawVal := jsSubstringLessOneUnit(fwd.upTo(valEnd+utf8.UTFMax), valStart+1, valEnd)
		result := applyTagConversion(tag, rawVal, tagHandles)
		if tagAnchorName != "" {
			ys.record(anchors, tagAnchorName, result)
		}
		tknTin := TX
		switch result.(type) {
		case float64:
			tknTin = NR
		case bool:
			tknTin = VL
		}
		if result == nil {
			tknTin = VL
		}
		tkn := lex.Token(tinToName(tknTin), tknTin, result, fwd.sub(0, valEnd))
		advanceCol(pnt, fwd, valEnd)
		return tkn
	}

	// Unquoted value. A `#` straight after the tag's space starts a
	// comment, so the value is empty (`!!str #c` is "").
	for nextPlain == nil && fwd.has(valEnd) && fwd.b(valEnd) != '\n' && fwd.b(valEnd) != '\r' &&
		fwd.b(valEnd) != ',' && fwd.b(valEnd) != '}' && fwd.b(valEnd) != ']' {
		if valEnd == valStart && fwd.b(valEnd) == '#' && valStart > 0 &&
			(fwd.b(valStart-1) == ' ' || fwd.b(valStart-1) == '\t') {
			break
		}
		if fwd.b(valEnd) == ':' && (!fwd.has(valEnd+1) || fwd.b(valEnd+1) == ' ' ||
			fwd.b(valEnd+1) == '\n' || fwd.b(valEnd+1) == '\r') {
			break
		}
		if fwd.b(valEnd) == ' ' && fwd.has(valEnd+1) && fwd.b(valEnd+1) == '#' {
			break
		}
		valEnd++
	}
	rawVal := trimRight(fwd.sub(valStart, valEnd))
	if nextPlain != nil {
		rawVal = nextPlain.text
		valEnd = valStart + nextPlain.consumed
	}
	result := applyTagConversion(tag, rawVal, tagHandles)
	if tagAnchorName != "" {
		ys.record(anchors, tagAnchorName, result)
	}
	tknTin := TX
	switch result.(type) {
	case string:
		if result.(string) == "" {
			tknTin = ST
		} else {
			tknTin = TX
		}
	case float64:
		tknTin = NR
	case bool:
		tknTin = VL
	}
	if result == nil {
		tknTin = VL
	}
	tkn := lex.Token(tinToName(tknTin), tknTin, result, fwd.sub(0, valEnd))
	advanceCol(pnt, fwd, valEnd)
	return tkn
}

// handleExplicitKey processes ? key\n: value patterns.
func handleExplicitKey(lex *tabnas.Lex, pnt *tabnas.Point, ys *yamlSource, fwd fwdText,
	pendingExplicitCL *bool, pendingTokens *[]*tabnas.Token,
	TX, CL, VL, IN tabnas.Tin) *tabnas.Token {

	start := 1
	if fwd.has(1) && (fwd.b(1) == ' ' || fwd.b(1) == '\t') {
		start = 2
	}

	// Collect key text.
	keyEnd := start
	for fwd.has(keyEnd) && fwd.b(keyEnd) != '\n' && fwd.b(keyEnd) != '\r' {
		if fwd.b(keyEnd) == ' ' && fwd.has(keyEnd+1) && fwd.b(keyEnd+1) == '#' {
			break
		}
		keyEnd++
	}
	key := trimRight(fwd.sub(start, keyEnd))
	// Strip !!type tags from explicit keys (mirrors src/yaml.ts:1455-1461).
	if m := explicitKeyTagRe.FindStringSubmatch(key); m != nil {
		key = m[2]
	}
	// A quoted explicit key is the scalar inside the quotes (`? "k"` is k),
	// and its token is a string's, as a quoted implicit key's is, so that a
	// quoted `<<` is no merge key here either (mirrors src/yaml.ts).
	rawKey := key
	key = unquoteWholeScalar(key)
	quotedKey := key != rawKey
	consumed := keyEnd

	// Skip comment at end of key line.
	for fwd.has(consumed) && fwd.b(consumed) != '\n' && fwd.b(consumed) != '\r' {
		consumed++
	}
	beforeNewline := consumed

	// Consume newline.
	if fwd.has(consumed) && fwd.b(consumed) == '\r' {
		consumed++
	}
	if fwd.has(consumed) && fwd.b(consumed) == '\n' {
		consumed++
	}

	// Check for continuation lines.
	qIndent := 0
	here := ys.pos()
	li := ys.lineStart(here)
	for li < here && ys.b(li) == ' ' {
		qIndent++
		li++
	}

	// Handle block scalar keys (| or >). Mirrors src/yaml.ts:1481-1530.
	if bm := explicitKeyBlockScalarRe.FindStringSubmatch(key); bm != nil {
		isFolded := bm[1] == ">"
		chomp := bm[2]
		explicitIndent := 0
		if bm[3] != "" {
			explicitIndent, _ = strconv.Atoi(bm[3])
		}
		// Collect block scalar content lines.
		var blockLines []string
		contentIndent := 0
		for fwd.has(consumed) {
			lineIndent := 0
			for fwd.has(consumed+lineIndent) && fwd.b(consumed+lineIndent) == ' ' {
				lineIndent++
			}
			afterSpaces := consumed + lineIndent
			// Empty line or line with only spaces.
			if !fwd.has(afterSpaces) || fwd.b(afterSpaces) == '\n' || fwd.b(afterSpaces) == '\r' {
				blockLines = append(blockLines, "")
				consumed = afterSpaces
				if fwd.has(consumed) && fwd.b(consumed) == '\r' {
					consumed++
				}
				if fwd.has(consumed) && fwd.b(consumed) == '\n' {
					consumed++
				}
				continue
			}
			// Determine content indent from first non-empty line.
			if contentIndent == 0 {
				if explicitIndent > 0 {
					contentIndent = qIndent + explicitIndent
				} else {
					contentIndent = lineIndent
				}
			}
			// Line must be indented more than ? to be content.
			if lineIndent < contentIndent {
				break
			}
			// Collect line content.
			lineEnd := afterSpaces
			for fwd.has(lineEnd) && fwd.b(lineEnd) != '\n' && fwd.b(lineEnd) != '\r' {
				lineEnd++
			}
			blockLines = append(blockLines, fwd.sub(consumed+contentIndent, lineEnd))
			consumed = lineEnd
			if fwd.has(consumed) && fwd.b(consumed) == '\r' {
				consumed++
			}
			if fwd.has(consumed) && fwd.b(consumed) == '\n' {
				consumed++
			}
		}
		// Apply chomping: remove trailing empty lines for non-keep.
		if chomp != "+" {
			for len(blockLines) > 0 && blockLines[len(blockLines)-1] == "" {
				blockLines = blockLines[:len(blockLines)-1]
			}
		}
		if isFolded {
			key = strings.Join(blockLines, " ") + "\n"
		} else {
			key = strings.Join(blockLines, "\n") + "\n"
		}
		if chomp == "-" {
			key = strings.TrimSuffix(key, "\n")
		}
	} else {
		// Scan continuation lines (plain scalar multiline key).
		for fwd.has(consumed) {
			lineIndent := 0
			for fwd.has(consumed+lineIndent) && fwd.b(consumed+lineIndent) == ' ' {
				lineIndent++
			}
			afterSpaces := consumed + lineIndent
			if fwd.has(afterSpaces) && fwd.b(afterSpaces) == '#' {
				for fwd.has(afterSpaces) && fwd.b(afterSpaces) != '\n' && fwd.b(afterSpaces) != '\r' {
					afterSpaces++
				}
				beforeNewline = afterSpaces
				if fwd.has(afterSpaces) && fwd.b(afterSpaces) == '\r' {
					afterSpaces++
				}
				if fwd.has(afterSpaces) && fwd.b(afterSpaces) == '\n' {
					afterSpaces++
				}
				consumed = afterSpaces
				continue
			}
			if lineIndent > qIndent && fwd.has(afterSpaces) &&
				fwd.b(afterSpaces) != ':' && fwd.b(afterSpaces) != '?' && fwd.b(afterSpaces) != '-' {
				contEnd := afterSpaces
				for fwd.has(contEnd) && fwd.b(contEnd) != '\n' && fwd.b(contEnd) != '\r' {
					if fwd.b(contEnd) == ' ' && fwd.has(contEnd+1) && fwd.b(contEnd+1) == '#' {
						break
					}
					contEnd++
				}
				contText := trimRight(fwd.sub(afterSpaces, contEnd))
				if len(contText) > 0 {
					key += " " + contText
				}
				consumed = contEnd
				beforeNewline = consumed
				if fwd.has(consumed) && fwd.b(consumed) == '\r' {
					consumed++
				}
				if fwd.has(consumed) && fwd.b(consumed) == '\n' {
					consumed++
				}
				continue
			}
			break
		}
	}

	// Check if next line starts with ":".
	hasValue := false
	valConsumed := consumed
	ci := consumed
	for fwd.has(ci) && fwd.b(ci) == ' ' {
		ci++
	}
	if fwd.has(ci) && fwd.b(ci) == ':' &&
		(!fwd.has(ci+1) || fwd.b(ci+1) == ' ' || fwd.b(ci+1) == '\t' ||
			fwd.b(ci+1) == '\n' || fwd.b(ci+1) == '\r') {
		hasValue = true
		valConsumed = ci + 1
		if fwd.has(valConsumed) && (fwd.b(valConsumed) == ' ' || fwd.b(valConsumed) == '\t') {
			valConsumed++
		}
	}

	// The key's token is cut here, where its `?` stands, before the cursor
	// moves on to its value: a token's place is where it starts. Its source
	// spans the consumed key text (mirrors src/yaml.ts).
	srcEnd := keyEnd
	if hasValue {
		srcEnd = consumed
	}
	var keyTkn *tabnas.Token
	if quotedKey {
		keyTkn = lex.Token("#ST", tabnas.TinST, key, fwd.sub(0, srcEnd))
	} else {
		keyTkn = lex.Token("#TX", TX, key, fwd.sub(0, srcEnd))
	}

	if hasValue {
		pnt.SI += valConsumed
		// Characters, not bytes: `consumed` and `valConsumed` are BYTE
		// indices into fwd, so a non-ASCII key set the following indent
		// column too far right by that key's extra bytes.
		indent := utf8.RuneCountInString(fwd.sub(consumed, valConsumed))
		ys.place(pnt)

		// If there's inline content after `: ` on the same line that itself
		// starts a block mapping/sequence (e.g. `: get:\n      summary: ...`),
		// emit CL + IN now so the inner block has a proper indent context.
		// Mirrors src/yaml.ts:1891-1931.
		needsIndent := false
		if fwd.has(valConsumed) {
			nextCh := fwd.b(valConsumed)
			if nextCh != '\n' && nextCh != '\r' &&
				nextCh != '"' && nextCh != '\'' &&
				nextCh != '[' && nextCh != '{' && nextCh != '!' {
				// Look for ` ' or ':' at end of line — indicates a block-mapping key.
				le := valConsumed
				for fwd.has(le) && fwd.b(le) != '\n' && fwd.b(le) != '\r' {
					le++
				}
				for ri := valConsumed; ri < le; ri++ {
					if fwd.b(ri) == ':' {
						nc := byte(0)
						if fwd.has(ri + 1) {
							nc = fwd.b(ri + 1)
						}
						if nc == ' ' || nc == '\t' || nc == '\n' || nc == '\r' || ri+1 == le {
							needsIndent = true
							break
						}
					}
				}
				// Or sequence indicator (`- `), which a line break or the
				// source's end follows too when its entry is empty.
				if !needsIndent && nextCh == '-' && (!fwd.has(valConsumed+1) ||
					fwd.b(valConsumed+1) == ' ' || fwd.b(valConsumed+1) == '\t' ||
					fwd.b(valConsumed+1) == '\n' || fwd.b(valConsumed+1) == '\r') {
					needsIndent = true
				}
			}
		}
		if needsIndent {
			clTkn := lex.Token("#CL", CL, 1, ": ")
			inTkn := lex.Token("#IN", IN, indent, "")
			// Kept at their source position, for the cut that hands them
			// over (see the matcher).
			clTkn.SI += ys.base
			inTkn.SI += ys.base
			*pendingTokens = append(*pendingTokens, clTkn, inTkn)
		} else {
			*pendingExplicitCL = true
		}
	} else {
		// No `:` follows: the cursor stops before the line break, so the
		// line break handler emits the indent for the mapping going on.
		pnt.SI += beforeNewline
		ys.place(pnt)
		clTkn := lex.Token("#CL", CL, 1, ": ")
		vlTkn := lex.Token("#VL", VL, nil, "")
		clTkn.SI += ys.base
		vlTkn.SI += ys.base
		*pendingTokens = append(*pendingTokens, clTkn, vlTkn)
	}

	return keyTkn
}

// handleDocMarker processes --- and ... document markers.
// handleDocMarker emits a #DS for `---` or #DE for `...`, consuming the
// rest of the marker line (including any trailing comment + newline) so the
// next matcher call lands on the next document's content with no spurious
// #IN. Inline content on the same line as the marker (--- foo) is left
// for subsequent matcher calls.
func handleDocMarker(lex *tabnas.Lex, pnt *tabnas.Point, fwd fwdText,
	DS, DE tabnas.Tin) *tabnas.Token {

	isEnd := fwd.b(0) == '.'
	// The token is cut where the marker stands, before the cursor moves.
	var tkn *tabnas.Token
	if isEnd {
		tkn = lex.Token("#DE", DE, tabnas.Undefined, "...")
	} else {
		tkn = lex.Token("#DS", DS, tabnas.Undefined, "---")
	}
	pos := 3
	// Skip trailing whitespace after marker.
	for fwd.has(pos) && (fwd.b(pos) == ' ' || fwd.b(pos) == '\t') {
		pos++
	}
	hasInline := fwd.has(pos) &&
		fwd.b(pos) != '\n' && fwd.b(pos) != '\r' && fwd.b(pos) != '#'

	if !hasInline {
		// Skip trailing comment, then consume the line terminator.
		for fwd.has(pos) && fwd.b(pos) != '\n' && fwd.b(pos) != '\r' {
			pos++
		}
		if fwd.has(pos) && fwd.b(pos) == '\r' {
			pos++
		}
		if fwd.has(pos) && fwd.b(pos) == '\n' {
			pos++
			pnt.RI++
		}
		pnt.CI = 1 // column 1 at start of next line
	} else {
		// Characters, not bytes — `pos` is a BYTE index into fwd, and the
		// TypeScript half advances by the same expression over UTF-16
		// indices. Inline content after a `---` marker is where this
		// shows.
		pnt.CI += utf8.RuneCountInString(fwd.sub(0, pos))
	}
	pnt.SI += pos
	return tkn
}

// handleDoubleQuotedString processes YAML double-quoted strings.
func handleDoubleQuotedString(lex *tabnas.Lex, pnt *tabnas.Point, fwd fwdText, ST tabnas.Tin) *tabnas.Token {
	i := 1
	// The value is built in a byte slice: a string added to a character at
	// a time costs a copy of all it holds for each one.
	var val []byte
	escapedUpTo := 0
	rows := 0
	lastNewlineEnd := 0

	// A `\u` or `\U` escape naming a HIGH surrogate, held back until the
	// next escape either completes the pair or does not. The canonical
	// handler appends UTF-16 code units (`String.fromCharCode`, and
	// `fromCodePoint` gives the same unit for a surrogate value), so
	// `\uD83D\uDE00` is one astral character there and not two escapes.
	// A Go string holds UTF-8, so the pair is combined here before it is
	// written, and a surrogate that never finds its partner becomes
	// U+FFFD, which is what `string(rune(n))` made of every one before.
	pendingHigh := int64(-1)
	flushSurrogate := func() {
		if pendingHigh >= 0 {
			val = append(val, "\uFFFD"...)
			pendingHigh = -1
		}
	}
	pushCodeUnit := func(n int64) {
		switch {
		case 0xD800 <= n && n <= 0xDBFF:
			flushSurrogate()
			pendingHigh = n
		case 0xDC00 <= n && n <= 0xDFFF:
			if pendingHigh >= 0 {
				val = append(val, string(rune(0x10000+(pendingHigh-0xD800)<<10+(n-0xDC00)))...)
				pendingHigh = -1
			} else {
				val = append(val, "\uFFFD"...)
			}
		default:
			flushSurrogate()
			val = append(val, string(rune(n))...)
		}
	}

	for fwd.has(i) && fwd.b(i) != '"' {
		if fwd.b(i) == '\\' {
			i++
			if !fwd.has(i) {
				break
			}
			esc := fwd.b(i)
			// Anything but a code-unit escape or a line continuation
			// separates a high surrogate from the low one it needed.
			if esc != 'x' && esc != 'u' && esc != 'U' && esc != '\n' && esc != '\r' {
				flushSurrogate()
			}
			switch esc {
			case 'n':
				val = append(val, "\n"...)
				i++
				escapedUpTo = len(val)
			case 't':
				val = append(val, "\t"...)
				i++
				escapedUpTo = len(val)
			case 'r':
				val = append(val, "\r"...)
				i++
				escapedUpTo = len(val)
			case '"':
				val = append(val, "\""...)
				i++
				escapedUpTo = len(val)
			case '\\':
				val = append(val, "\\"...)
				i++
				escapedUpTo = len(val)
			case '/':
				val = append(val, "/"...)
				i++
				escapedUpTo = len(val)
			case 'b':
				val = append(val, "\b"...)
				i++
				escapedUpTo = len(val)
			case 'f':
				val = append(val, "\f"...)
				i++
				escapedUpTo = len(val)
			case 'a':
				val = append(val, "\x07"...)
				i++
				escapedUpTo = len(val)
			case 'e':
				val = append(val, "\x1b"...)
				i++
				escapedUpTo = len(val)
			case 'v':
				val = append(val, "\v"...)
				i++
				escapedUpTo = len(val)
			case '0':
				val = append(val, "\x00"...)
				i++
				escapedUpTo = len(val)
			case '\t':
				// Escaped literal tab (mirrors src/yaml.ts:1734): mark it
				// non-trimmable so line folding preserves it.
				val = append(val, "\t"...)
				i++
				escapedUpTo = len(val)
			case ' ':
				val = append(val, " "...)
				i++
				escapedUpTo = len(val)
			case '_':
				val = append(val, "\u00a0"...)
				i++
				escapedUpTo = len(val)
			case 'N':
				val = append(val, "\u0085"...)
				i++
				escapedUpTo = len(val)
			case 'L':
				val = append(val, "\u2028"...)
				i++
				escapedUpTo = len(val)
			case 'P':
				val = append(val, "\u2029"...)
				i++
				escapedUpTo = len(val)
			case 'x', 'u', 'U':
				// `fwd.substring(i + 1, i + 1 + width)`: a FIXED WIDTH
				// window, not a run of hexadecimal digits. It routinely
				// holds the closing quote or the rest of the line, and the
				// canonical handler reads a number out of it with
				// `parseInt`, which takes the longest prefix it can. The
				// width counts UTF-16 code units, and the cursor after it is
				// `width + 1` units along whatever the window held.
				width := 2
				if esc == 'u' {
					width = 4
				} else if esc == 'U' {
					width = 8
				}
				digits, end, splitLow := utf16Window(fwd.upTo(i+1+4*width+utf8.UTFMax), i+1, width)
				n := jsParseInt16(digits)
				if esc == 'U' {
					// `String.fromCodePoint` throws on anything that is not
					// a code point, and the document is refused.
					code, ok := jsFromCodePoint(n)
					if !ok {
						return lex.Bad("unexpected")
					}
					pushCodeUnit(code)
				} else {
					// `String.fromCharCode` takes `ToUint16` instead, so it
					// never throws and an unreadable window is a NUL.
					pushCodeUnit(jsToUint16(n))
				}
				i = end
				escapedUpTo = len(val)
				if splitLow >= 0 {
					// The canonical cursor lands one unit into the character
					// the window cut, on its LOW surrogate, and the scan
					// appends that unit as a character of its own. Put
					// through the same pairing an escape goes through, it
					// completes a high surrogate the escape left pending.
					pushCodeUnit(splitLow)
					_, size := utf8.DecodeRuneInString(fwd.sub(i, i+utf8.UTFMax))
					i += size
				}
			case '\n', '\r':
				// Escaped newline: line continuation.
				if esc == '\r' && fwd.has(i+1) && fwd.b(i+1) == '\n' {
					i++
				}
				i++
				rows++
				lastNewlineEnd = i
				for fwd.has(i) && (fwd.b(i) == ' ' || fwd.b(i) == '\t') {
					i++
				}
			default:
				val = append(val, string(esc)...)
				i++
			}
		} else if fwd.b(i) == '\n' || fwd.b(i) == '\r' {
			flushSurrogate()
			// Flow scalar line folding.
			trimTo := len(val)
			for trimTo > escapedUpTo && (val[trimTo-1] == ' ' || val[trimTo-1] == '\t') {
				trimTo--
			}
			val = val[:trimTo]
			emptyLines := 0
			for fwd.has(i) && (fwd.b(i) == '\n' || fwd.b(i) == '\r') {
				if fwd.b(i) == '\r' {
					i++
				}
				if fwd.has(i) && fwd.b(i) == '\n' {
					i++
				}
				emptyLines++
				rows++
				lastNewlineEnd = i
				for fwd.has(i) && (fwd.b(i) == ' ' || fwd.b(i) == '\t') {
					i++
				}
			}
			if emptyLines > 1 {
				for e := 1; e < emptyLines; e++ {
					val = append(val, "\n"...)
				}
			} else {
				val = append(val, " "...)
			}
		} else {
			// Append the source byte as-is so multi-byte UTF-8 sequences
			// survive intact. `string(byte)` would treat the byte value as
			// a Unicode codepoint and re-encode it as UTF-8, mangling any
			// non-ASCII byte that is part of a multi-byte sequence.
			flushSurrogate()
			val = append(val, fwd.sub(i, i+1)...)
			i++
		}
	}
	flushSurrogate()
	if fwd.has(i) && fwd.b(i) == '"' {
		i++
	}
	tkn := lex.Token("#ST", ST, string(val), fwd.sub(0, i))
	pnt.SI += i
	pnt.RI += rows
	// Characters, not bytes — `i` and `lastNewlineEnd` are BYTE indices
	// into fwd. See advanceCol.
	//
	// The `rows > 0` branch has no TypeScript counterpart at all: that
	// port does a bare `pnt.cI += i` for a quoted scalar and never
	// touches `rI`, so a multi-line quoted string leaves its row and
	// column wrong there in a way this port does not. Deliberately left
	// as it is — this change is about the UNIT, and closing that
	// structural gap means deciding which port is right about rows,
	// which is a separate question with its own answer.
	if rows > 0 {
		pnt.CI = utf8.RuneCountInString(fwd.sub(lastNewlineEnd, i))
	} else {
		pnt.CI += utf8.RuneCountInString(fwd.sub(0, i))
	}
	return tkn
}

// handleSingleQuotedString processes YAML single-quoted strings.
func handleSingleQuotedString(lex *tabnas.Lex, pnt *tabnas.Point, fwd fwdText, ST tabnas.Tin) *tabnas.Token {
	i := 1
	// Built in a byte slice, as handleDoubleQuotedString builds its value.
	var val []byte
	rows := 0
	lastNewlineEnd := 0
	for fwd.has(i) {
		if fwd.b(i) == '\'' {
			if fwd.has(i+1) && fwd.b(i+1) == '\'' {
				val = append(val, "'"...)
				i += 2
			} else {
				i++
				break
			}
		} else if fwd.b(i) == '\n' || fwd.b(i) == '\r' {
			// Flow scalar line folding.
			val = bytes.TrimRight(val, " \t")
			emptyLines := 0
			for fwd.has(i) && (fwd.b(i) == '\n' || fwd.b(i) == '\r') {
				if fwd.b(i) == '\r' {
					i++
				}
				if fwd.has(i) && fwd.b(i) == '\n' {
					i++
				}
				emptyLines++
				rows++
				lastNewlineEnd = i
				for fwd.has(i) && (fwd.b(i) == ' ' || fwd.b(i) == '\t') {
					i++
				}
			}
			if emptyLines > 1 {
				for e := 1; e < emptyLines; e++ {
					val = append(val, "\n"...)
				}
			} else {
				val = append(val, " "...)
			}
		} else {
			// Append the source byte as-is so multi-byte UTF-8 sequences
			// survive intact. `string(byte)` would treat the byte value as
			// a Unicode codepoint and re-encode it as UTF-8, mangling any
			// non-ASCII byte that is part of a multi-byte sequence.
			val = append(val, fwd.sub(i, i+1)...)
			i++
		}
	}
	tkn := lex.Token("#ST", ST, string(val), fwd.sub(0, i))
	pnt.SI += i
	pnt.RI += rows
	// Characters, not bytes — `i` and `lastNewlineEnd` are BYTE indices
	// into fwd. See advanceCol.
	//
	// The `rows > 0` branch has no TypeScript counterpart at all: that
	// port does a bare `pnt.cI += i` for a quoted scalar and never
	// touches `rI`, so a multi-line quoted string leaves its row and
	// column wrong there in a way this port does not. Deliberately left
	// as it is — this change is about the UNIT, and closing that
	// structural gap means deciding which port is right about rows,
	// which is a separate question with its own answer.
	if rows > 0 {
		pnt.CI = utf8.RuneCountInString(fwd.sub(lastNewlineEnd, i))
	} else {
		pnt.CI += utf8.RuneCountInString(fwd.sub(0, i))
	}
	return tkn
}

// handleNumericColon handles plain scalars starting with digits that contain
// colons (e.g. 20:03:20), trailing commas (e.g. 12,), or non-numeric text
// after a space (e.g. "64 characters, hexadecimal.") — captured before the
// number matcher grabs just the leading digits. Mirrors src/yaml.ts:2204-2266.
//
// skipNumberMatch is set to true when trailing text is detected so the
// NumberCheck callback skips the number matcher and lets TextCheck handle
// the scalar (with multiline continuation support).
func handleNumericColon(lex *tabnas.Lex, pnt *tabnas.Point, ys *yamlSource, fwd fwdText, TX tabnas.Tin, skipNumberMatch *bool, flowState *flowScanState, core bool) *tabnas.Token {
	flowState.advance(ys, ys.pos())
	inFlow := flowState.depth > 0

	hasEmbeddedColon := false
	hasTrailingText := false
	hasBlockComma := false
	// The `:` that ends a plain scalar: one before a blank, a line break or
	// the end of the source.
	endsPlain := func(i int) bool {
		return fwd.b(i) == ':' && fwd.has(i) && (!fwd.has(i+1) || fwd.b(i+1) == ' ' ||
			fwd.b(i+1) == '\t' || fwd.b(i+1) == '\n' || fwd.b(i+1) == '\r')
	}
	pi := 1
	for fwd.has(pi) && fwd.b(pi) != '\n' && fwd.b(pi) != '\r' {
		// The scalar is a key, and ends here: `12:30:` then a block is the
		// key 12:30, and the scan once went on over its colon, which the
		// token then took (`127.0.0.1:5000:` as a key, in Docker's
		// description).
		if endsPlain(pi) {
			break
		}
		if fwd.b(pi) == ':' {
			// An embedded colon does not end the scan: the scalar can go on
			// past a space ("09:00 AM"), which only the trailing-text branch
			// reads as one scalar (tabnas/yaml#90).
			hasEmbeddedColon = true
			pi++
			continue
		}
		// A COMMA IS NOT A SEPARATOR IN BLOCK CONTEXT.
		//
		// Flow indicators only indicate inside a flow collection, so in block
		// context `example: 1,2,3` is the plain scalar "1,2,3" — not a number,
		// a separator, and two more numbers.
		//
		// The scan CONTINUES rather than breaking, so a scalar that also has a
		// space with text after it ("12, hexadecimal") still reaches the
		// trailing-text branch, which handles spaces and multiline
		// continuation that the token scan cannot.
		if fwd.b(pi) == ',' {
			if inFlow {
				break
			}
			hasBlockComma = true
			pi++
			continue
		}
		if fwd.b(pi) == ' ' || fwd.b(pi) == '\t' {
			// Check if after the space there are non-separator characters,
			// meaning this is a plain scalar like "64 characters, hexadecimal."
			si := pi
			for fwd.has(si) && (fwd.b(si) == ' ' || fwd.b(si) == '\t') {
				si++
			}
			if fwd.has(si) && fwd.b(si) != '\n' && fwd.b(si) != '\r' &&
				fwd.b(si) != '#' && fwd.b(si) != ':' {
				hasTrailingText = true
			}
			break
		}
		pi++
	}
	// TRAILING TEXT FIRST. A scalar can be both ("12, hexadecimal"), and the
	// token scan below stops at the first space, which would truncate it to
	// "12,". TextCheck takes the whole scalar, continuation lines included.
	// In flow context too, as the canonical takes this branch.
	if hasTrailingText {
		*skipNumberMatch = true
		return nil
	}
	// A `#` inside the scalar's token follows a non-blank character, and YAML
	// starts a comment only at a `#` after white space, so `80#` is the plain
	// scalar "80#" (tabnas/yaml#95). Outside a flow collection `[` `]` `{`
	// `}` indicate nothing either, so `5[` and `12[x]` are plain scalars too
	// (tabnas/yaml#99). TextCheck reads them whole.
	tokenEnd := 0
	for fwd.has(tokenEnd) && fwd.b(tokenEnd) != ' ' && fwd.b(tokenEnd) != '\t' &&
		fwd.b(tokenEnd) != '\n' && fwd.b(tokenEnd) != '\r' && !endsPlain(tokenEnd) &&
		!(inFlow && (fwd.b(tokenEnd) == ',' || fwd.b(tokenEnd) == ']' || fwd.b(tokenEnd) == '}')) {
		tokenEnd++
	}
	token := fwd.sub(0, tokenEnd)
	if strings.IndexByte(token, '#') >= 0 || (!inFlow && strings.ContainsAny(token, "[]{}")) {
		*skipNumberMatch = true
		return nil
	}
	// A scalar that runs on to the next line is one plain scalar, and so a
	// string: `a: 12` with `more` indented below it is "12 more", and so are
	// `12:30` and `1,2` with a line below them. The number matcher took the
	// 12, or this branch the `12:30`, and the next line then failed the
	// parse, or in a flow collection was read as a second member. Only a
	// token that ends its line can run on, so only then is the scalar
	// scanned as the text handler scans it.
	rest := tokenEnd
	for fwd.has(rest) && (fwd.b(rest) == ' ' || fwd.b(rest) == '\t') {
		rest++
	}
	if fwd.has(rest) && (fwd.b(rest) == '\n' || fwd.b(rest) == '\r') &&
		plainScalarAt(ys, ys.pos(), flowState).rows > 0 {
		*skipNumberMatch = true
		return nil
	}

	if hasEmbeddedColon || hasBlockComma {
		// Scan to the end of the plain scalar token: a blank, a line break,
		// the source's end, a `:` that ends it, or in a flow collection its
		// `,` `]` `}` (`[1, 12:30]` holds "12:30", not "12:30,").
		end := 0
		for fwd.has(end) && fwd.b(end) != ' ' && fwd.b(end) != '\t' &&
			fwd.b(end) != '\n' && fwd.b(end) != '\r' && !endsPlain(end) &&
			!(inFlow && (fwd.b(end) == ',' || fwd.b(end) == ']' || fwd.b(end) == '}')) {
			end++
		}
		text := fwd.sub(0, end)
		tkn := lex.Token("#TX", TX, text, text)
		advanceCol(pnt, fwd, end)
		return tkn
	}

	// Under the core schema a token that is not one of its number forms is
	// a string (`0b11`, `1_000`, `-0x30`), so it goes to the text handler,
	// and the number matcher, which reads jsonic's number syntax, never
	// sees it.
	if core {
		if _, ok := coreNumber(token); !ok {
			*skipNumberMatch = true
			return nil
		}
	}
	return nil
}

// applyTagConversion applies !!type tag conversion to a raw value.
func applyTagConversion(tag, rawVal string, tagHandles map[string]string) any {
	if _, ok := tagHandles["!!"]; ok {
		return rawVal // Custom tag handle — don't apply built-in conversion.
	}
	switch tag {
	case "str":
		return rawVal
	case "int":
		// yamlTagInt: the core schema's hex and octal forms, then
		// `parseInt(rawVal, 10)`. A tag that cannot read its value still
		// applies: the result is NaN, a number, not the text.
		return yamlTagInt(rawVal)
	case "float":
		// yamlTagFloat: the core schema's infinities and NaN, then
		// `parseFloat(rawVal)`, the same way.
		return yamlTagFloat(rawVal)
	case "bool":
		return rawVal == "true" || rawVal == "True" || rawVal == "TRUE"
	case "null":
		return nil
	default:
		return rawVal
	}
}

var (
	tagHexRe = regexp.MustCompile(`^([-+]?)0x([0-9a-fA-F]+)$`)
	tagOctRe = regexp.MustCompile(`^([-+]?)0o([0-7]+)$`)
	tagInfRe = regexp.MustCompile(`^([-+]?)\.(inf|Inf|INF)$`)
	tagNanRe = regexp.MustCompile(`^\.(nan|NaN|NAN)$`)
)

// yamlTagInt is the value a !!int tag gives its text: YAML's core-schema
// hex (0x1f) and octal (0o17) forms, then a decimal parse. Mirrors
// yamlTagInt in src/yaml.ts.
func yamlTagInt(raw string) any {
	base := 16
	m := tagHexRe.FindStringSubmatch(raw)
	if m == nil {
		base = 8
		m = tagOctRe.FindStringSubmatch(raw)
	}
	if m != nil {
		// Exact, then rounded to the nearest float64 (ties to even) as
		// JavaScript's parseInt does, so a value past 64 bits is not lost.
		n, _ := new(big.Int).SetString(m[2], base)
		v, _ := new(big.Float).SetInt(n).Float64()
		if m[1] == "-" {
			v = -v
		}
		return v
	}
	return jsParseInt(raw)
}

// yamlTagFloat is the value a !!float tag gives its text: the core
// schema's infinities and not-a-number, then a decimal parse. Mirrors
// yamlTagFloat in src/yaml.ts.
func yamlTagFloat(raw string) any {
	if m := tagInfRe.FindStringSubmatch(raw); m != nil {
		if m[1] == "-" {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	if tagNanRe.MatchString(raw) {
		return math.NaN()
	}
	return jsParseFloat(raw)
}

// tinToName converts a Tin to its name string.
func tinToName(tin tabnas.Tin) string {
	switch tin {
	case tabnas.TinTX:
		return "#TX"
	case tabnas.TinNR:
		return "#NR"
	case tabnas.TinST:
		return "#ST"
	case tabnas.TinVL:
		return "#VL"
	case tabnas.TinOB:
		return "#OB"
	case tabnas.TinCB:
		return "#CB"
	case tabnas.TinOS:
		return "#OS"
	case tabnas.TinCS:
		return "#CS"
	case tabnas.TinCL:
		return "#CL"
	case tabnas.TinCA:
		return "#CA"
	case tabnas.TinZZ:
		return "#ZZ"
	default:
		return "#UK"
	}
}

// --- BEGIN EMBEDDED yaml-grammar.jsonic ---
const grammarText = `
# YAML Grammar Definition
# Parsed by a standard Tabnas instance and passed to tabnas.grammar()
# Function references (@ prefixed) are resolved against the refs map.
# State handlers (bo/ao/bc/ac) remain wired in code, since they use
# closures over per-parse state (anchors, pendingAnchors, etc.).

{
  # Amend val rule: YAML indent/element-marker handling.
  rule: val: open: {
    alts: [
      # Doc-frame markers between docs mean an empty value here; back up so
      # the stream rule consumes the marker and starts the next document.
      { s: '#DS' b: 1 a: '@val-set-null' g: yaml }
      { s: '#DE' b: 1 a: '@val-set-null' g: yaml }
      { s: '#DR' b: 1 a: '@val-set-null' g: yaml }
      # Indent followed by content: push indent rule.
      { s: '#IN' c: '@val-indent-deeper' p: indent a: '@val-set-in-from-o0' g: yaml }
      # Same indent followed by element marker: list value at map level.
      { s: ['#IN' '#EL'] c: '@val-indent-eq-parent' p: yamlBlockList a: '@val-set-in-from-o0' g: yaml }
      # End of input means empty value.
      { s: '#ZZ' b: 1 a: '@val-set-null' g: yaml }
      # Same or lesser indent after a colon means empty value — backtrack.
      { s: '#IN' b: 1 u: { yamlEmpty: true } g: yaml }
      # This value is a list: a sequence's entry, or a document's root. A
      # block sequence cannot start on the line of the key it is the value
      # of (key: - a), so a pair's value is not one here.
      { s: '#EL' c: '@val-not-pair-value' p: yamlBlockList a: '@val-set-el-in' g: yaml }
    ]
    inject: { append: false }
  }
  rule: val: close: {
    alts: [
      # Doc-frame markers terminate val; back up for the stream rule.
      { s: '#DS' b: 1 g: 'yaml,end' }
      { s: '#DE' b: 1 g: 'yaml,end' }
      { s: '#DR' b: 1 g: 'yaml,end' }
      { s: '#IN' b: 1 g: 'yaml,close' }
    ]
    inject: { append: false }
  }

  # Indent rule: start for block content at a given indent.
  rule: indent: open: [
    # Key pair => map.
    { s: ['#KEY' '#CL'] p: map b: 2 g: yaml }
    # Element marker => block sequence. yamlBlockList, not jsonic's list:
    # list reads a '[' as its own opening bracket, so a flow sequence as the
    # first item (k:\n  - [1, 2]) became the block sequence itself, or
    # failed at the next item (tabnas/yaml#88).
    { s: '#EL' p: yamlBlockList g: yaml }
    # Flow collection as a block-mapping value on the FOLLOWING line:
    #     required:
    #       [a, b, c]
    # Valid YAML 1.2, and the inline spelling has always worked. The
    # indent rule opens at the deeper indent and meets a
    # flow opener, which only the val rule knows how to read, so hand it back
    # one token so val sees the bracket or brace itself.
    { s: '#OS' p: val b: 1 g: yaml }
    { s: '#OB' p: val b: 1 g: yaml }
    # Plain value after indent (for nested scalars).
    { s: '#KEY' a: '@indent-plain-value' g: yaml }
  ]

  # YAML block list: handles "- " sequences without consuming "[".
  rule: yamlBlockList: open: [
    # Element value is a key-value map: - key: val
    { s: ['#KEY' '#CL'] p: yamlElemMap b: 2 a: '@set-map-in' g: yaml }
    # Default: push to val for the element's value.
    { p: val g: yaml }
  ]
  rule: yamlBlockList: close: [
    # Doc-frame markers terminate list; back up for the stream rule.
    { s: '#DS' b: 1 g: 'yaml,end' }
    { s: '#DE' b: 1 g: 'yaml,end' }
    { s: '#DR' b: 1 g: 'yaml,end' }
    # Indent followed by element marker: next element at same level.
    { s: ['#IN' '#EL'] c: '@t0-eq-in' r: yamlBlockElem g: 'yaml,comma' }
    # Same or lesser indent: close list.
    { s: '#IN' c: '@t0-le-in' b: 1 g: 'yaml,close' }
    # Element marker at top level (no preceding newline).
    { s: '#EL' r: yamlBlockElem g: 'yaml,comma' }
    { s: '#ZZ' b: 1 g: 'yaml,end' }
  ]

  # Subsequent elements in a yamlBlockList (via rotation).
  rule: yamlBlockElem: open: [
    { s: ['#KEY' '#CL'] p: yamlElemMap b: 2 a: '@set-map-in' g: yaml }
    { p: val g: yaml }
  ]
  rule: yamlBlockElem: close: [
    # Doc-frame markers terminate elem; back up for the stream rule.
    { s: '#DS' b: 1 g: 'yaml,end' }
    { s: '#DE' b: 1 g: 'yaml,end' }
    { s: '#DR' b: 1 g: 'yaml,end' }
    { s: ['#IN' '#EL'] c: '@t0-eq-in' r: yamlBlockElem g: 'yaml,comma' }
    { s: '#IN' c: '@t0-le-in' b: 1 g: 'yaml,close' }
    { s: '#EL' r: yamlBlockElem g: 'yaml,comma' }
    { s: '#ZZ' b: 1 g: 'yaml,end' }
  ]

  # Amend list rule: close on dedent or same-indent non-element.
  rule: list: close: {
    alts: [
      # Doc-frame markers terminate list; back up for the stream rule.
      { s: '#DS' b: 1 g: 'yaml,end' }
      { s: '#DE' b: 1 g: 'yaml,end' }
      { s: '#DR' b: 1 g: 'yaml,end' }
      { s: '#IN' c: '@t0-le-in' b: 1 g: 'yaml,close' }
    ]
    inject: { append: false }
  }

  # Amend map rule: same-indent indent continues map with pair.
  rule: map: open: {
    alts: [
      { s: '#IN' c: '@o0-eq-in' r: pair g: yaml }
    ]
    inject: { append: false }
  }
  rule: map: close: {
    alts: [
      # Doc-frame markers terminate map; back up for the stream rule.
      { s: '#DS' b: 1 g: 'yaml,end' }
      { s: '#DE' b: 1 g: 'yaml,end' }
      { s: '#DR' b: 1 g: 'yaml,end' }
      { s: '#IN' c: '@t0-lt-in' b: 1 g: 'yaml,close' }
    ]
    inject: { append: false }
  }

  # Amend pair rule: end of input ends pair; dedent closes, same-indent repeats.
  # Also handle YAML flow-mapping shapes Tabnas doesn't have natively:
  # - implicit null values: {a, b: c}  — KEY followed directly by CA or CB
  # - explicit-key marker:  {? k : v}  — leading #QM is consumed
  rule: pair: open: {
    alts: [
      { s: ['#KEY' '#CA'] a: '@implicit-null-pair' b: 1 g: yaml }
      { s: ['#KEY' '#CB'] a: '@implicit-null-pair' b: 1 g: yaml }
      { s: ['#QM' '#KEY' '#CL'] p: val u: { pair: true } a: '@qm-pairkey' g: yaml }
      { s: ['#QM' '#KEY' '#CA'] a: '@qm-implicit-null-pair' b: 1 g: yaml }
      { s: ['#QM' '#KEY' '#CB'] a: '@qm-implicit-null-pair' b: 1 g: yaml }
      { s: '#ZZ' b: 1 g: 'yaml,end' }
    ]
    inject: { append: false }
  }
  rule: pair: close: {
    alts: [
      # Doc-frame markers terminate pair; back up for the stream rule.
      { s: '#DS' b: 1 g: 'yaml,end' }
      { s: '#DE' b: 1 g: 'yaml,end' }
      { s: '#DR' b: 1 g: 'yaml,end' }
      { s: '#IN' c: '@t0-eq-in' r: pair g: 'yaml,comma' }
      { s: '#IN' c: '@t0-lt-in' b: 1 g: 'yaml,close' }
    ]
    inject: { append: false }
  }

  # yamlElemMap: a mapping that starts in a sequence entry, "- key: val",
  # or "[key: val]" in a flow sequence. It only opens the mapping (its
  # before-open action makes the node) and hands the first pair, unread,
  # to yamlElemPair, which reads every pair. A pair rule opening on the
  # open mapping names the member in u.key before it pushes the value's
  # rule, so a consumer that follows rule events has the key before a
  # value that is a collection opens. When the rule that opened the
  # mapping named the first member as well, that consumer was never told
  # the key, and the first member's value opened ahead of it
  # (tabnas/yaml#105).
  rule: yamlElemMap: open: [
    { s: ['#KEY' '#CL'] r: yamlElemPair b: 2 g: yaml }
  ]

  # Every pair in a yamlElemMap, the first included.
  rule: yamlElemPair: open: [
    { s: ['#KEY' '#CL'] p: val a: '@elem-key' g: yaml }
  ]
  rule: yamlElemPair: close: [
    # Doc-frame markers terminate elem-pair; back up for the stream rule.
    { s: '#DS' b: 1 g: 'yaml,end' }
    { s: '#DE' b: 1 g: 'yaml,end' }
    { s: '#DR' b: 1 g: 'yaml,end' }
    { s: '#IN' c: '@t0-eq-map-in' r: yamlElemPair g: 'yaml,comma' }
    { s: '#IN' b: 1 g: 'yaml,close' }
    { s: '#CA' b: 1 g: 'yaml,comma' }
    { s: '#CS' b: 1 g: 'yaml,close' }
    { s: '#CB' b: 1 g: 'yaml,close' }
    { s: '#ZZ' g: 'yaml,end' }
  ]

  # Amend elem rule for YAML sequences ("- key: val" at top level of [ ... ]).
  # Also handle flow-sequence explicit-key entries: [? k : v] is a single-pair
  # map element. Eat the leading #QM, then back up KEY+CL so yamlElemMap
  # consumes them as a normal pair.
  rule: elem: open: {
    alts: [
      { s: ['#KEY' '#CL'] p: yamlElemMap b: 2 a: '@set-map-in' g: yaml }
      { s: ['#QM' '#KEY' '#CL'] p: yamlElemMap b: 2 a: '@set-map-in' g: yaml }
    ]
    inject: { append: false }
  }
  rule: elem: close: {
    alts: [
      # Doc-frame markers terminate elem; back up for the stream rule.
      { s: '#DS' b: 1 g: 'yaml,end' }
      { s: '#DE' b: 1 g: 'yaml,end' }
      { s: '#DR' b: 1 g: 'yaml,end' }
      { s: ['#IN' '#EL'] c: '@t0-eq-in' r: elem g: 'yaml,comma' }
      { s: '#IN' c: '@t0-eq-in' b: 1 g: 'yaml,close' }
      { s: '#IN' c: '@t0-lt-in' b: 1 g: 'yaml,close' }
      { s: '#EL' r: elem g: 'yaml,comma' }
    ]
    inject: { append: false }
  }
}
`

// --- END EMBEDDED yaml-grammar.jsonic ---

// configureGrammarRules installs the YAML grammar (alts from the declarative
// yaml-grammar.jsonic file) and wires state handlers (bo/ao/bc/ac) that need
// closure access to per-parse state.
func configureGrammarRules(j *tabnas.Tabnas, IN, EL tabnas.Tin, KEY []tabnas.Tin,
	CL, ZZ, CA, CS, CB, TX, ST, VL, NR, QM tabnas.Tin,
	anchors map[string]any, pendingAnchors *[]anchorInfo,
	literalMergeKey map[*tabnas.OrderedMap]bool, ys *yamlSource,
	openAnchors *map[string]int) {

	_ = IN
	_ = EL
	_ = KEY
	_ = CL
	_ = ZZ
	_ = CA
	_ = CS
	_ = CB
	_ = NR
	_ = VL

	// recursiveAlias fails the parse at tkn, with the code
	// yaml_recursive_alias, when it is an alias to an anchor whose node is
	// still open: an alias inside the node it names. It reports whether
	// it did. Mirrors recursiveAlias in src/yaml.ts, where a rule's action
	// or handler returns the bad token; here the action sets it as the
	// parse's error, which the parse loop raises.
	recursiveAlias := func(ctx *tabnas.Context, tkn *tabnas.Token) bool {
		if tkn == nil || tkn.Tin != VL {
			return false
		}
		name, ok := aliasMarker(tkn.Val)
		if !ok || (*openAnchors)[name] <= 0 {
			return false
		}
		failAt(ctx, tkn, "yaml_recursive_alias")
		return true
	}

	// Function refs used by the declarative grammar.
	refs := map[tabnas.FuncRef]any{
		"@val-indent-deeper": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			parentIn, hasParentIn := r.K["yamlIn"]
			listIn, hasListIn := r.K["yamlListIn"]
			if hasListIn && listIn != nil {
				if listInVal, ok := toInt(listIn); ok {
					if t0Val, ok := toInt(ctx.T0.Val); ok {
						if t0Val <= listInVal {
							return false
						}
					}
				}
			}
			if mapIn, ok := entryMapIn(r); ok {
				if t0Val, ok := toInt(ctx.T0.Val); ok && t0Val <= mapIn {
					return false
				}
			}
			if !hasParentIn || parentIn == nil {
				return true
			}
			if parentInVal, ok := toInt(parentIn); ok {
				if t0Val, ok := toInt(ctx.T0.Val); ok {
					return t0Val > parentInVal
				}
			}
			return true
		}),
		// A sequence at the indent of the key it is the value of, its
		// mapping's or a sequence entry's: `a:\n- x` and `- a:\n  - x`. The
		// key's column is the one that counts. A sequence entry's key
		// stands at its mapping's column, not at an enclosing mapping's,
		// and a sequence entry's own value has no key: a `-` at an
		// enclosing indent is that sequence's next entry (`a:\n- x\n-\n- y`,
		// and `v:` with no value before the next `-`).
		"@val-indent-eq-parent": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			parent := ""
			if r.Parent != nil && r.Parent != tabnas.NoRule {
				parent = r.Parent.Name
			}
			if parent == "yamlElemPair" {
				mapIn, ok := toInt(r.K["yamlMapIn"])
				t0Val, ok2 := toInt(ctx.T0.Val)
				return ok && ok2 && t0Val == mapIn
			}
			if parent == "yamlBlockList" || parent == "yamlBlockElem" {
				return false
			}
			parentIn, hasParentIn := r.K["yamlIn"]
			if !hasParentIn || parentIn == nil {
				return false
			}
			if parentInVal, ok := toInt(parentIn); ok {
				if t0Val, ok := toInt(ctx.T0.Val); ok {
					return t0Val == parentInVal
				}
			}
			return false
		}),
		// Whether a value may open a block sequence on its own line: not
		// when it is the value of a mapping's pair. YAML has no `key: - a`:
		// a block sequence starts on the line after its key. Read as one,
		// its entries' column was the dash's, so a second line under it
		// joined in, and `key: - a` with `- b` at the key's column lost the
		// second entry.
		"@val-not-pair-value": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if r.Parent == nil || r.Parent == tabnas.NoRule {
				return true
			}
			return r.Parent.Name != "pair" && r.Parent.Name != "yamlElemPair"
		}),
		"@val-set-in-from-o0": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if v, ok := toInt(r.O0.Val); ok {
				r.EnsureN()["in"] = v
			}
		}),
		"@val-set-null": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.Node = nil
		}),
		"@val-set-el-in": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.EnsureN()["in"] = r.O0.CI - 1
		}),
		// A scalar on the line after its key is the value its token read: a
		// number, a boolean or null as well as a string (`a:\n  1` is 1). An
		// alias's marker is resolved by the val that pushed this rule.
		"@indent-plain-value": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.Node = r.O0.Val
		}),
		// A block sequence entry's mapping stands at the column its content
		// starts at; a flow sequence's pair (`[a: 1]`) keeps the list's
		// indent and two, which no indent token reads.
		"@set-map-in": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if (r.Name == "yamlBlockList" || r.Name == "yamlBlockElem") && r.O0 != nil {
				// The line is read as the lexer holds it, with what the
				// source keeps behind its window: the key is the token the
				// lexer cut last but one, on the line the source keeps.
				ys.outside(ctx.Lex)
				r.EnsureK()["yamlMapIn"] = entryColumn(ys, r.O0.SI)
				return
			}
			r.EnsureK()["yamlMapIn"] = r.N["in"] + 2
		}),
		"@t0-eq-in": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if v, ok := toInt(ctx.T0.Val); ok {
				return v == r.N["in"]
			}
			return false
		}),
		"@t0-le-in": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if v, ok := toInt(ctx.T0.Val); ok {
				return v <= r.N["in"]
			}
			return false
		}),
		"@t0-lt-in": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if v, ok := toInt(ctx.T0.Val); ok {
				return v < r.N["in"]
			}
			return false
		}),
		"@o0-eq-in": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if v, ok := toInt(r.O0.Val); ok {
				return v == r.N["in"]
			}
			return false
		}),
		"@t0-eq-map-in": tabnas.AltCond(func(r *tabnas.Rule, ctx *tabnas.Context) bool {
			if v, ok := toInt(ctx.T0.Val); ok {
				if mapIn, ok := toInt(r.K["yamlMapIn"]); ok {
					return v == mapIn
				}
			}
			return false
		}),
		"@elem-key": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if recursiveAlias(ctx, r.O0) {
				return
			}
			r.EnsureU()["key"] = extractKey(r.O0, anchors)
		}),
		"@implicit-null-pair": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if recursiveAlias(ctx, r.O0) {
				return
			}
			key := extractKey(r.O0, anchors)
			r.EnsureU()["key"] = key
			storeMember(r, ctx, formatKey(key), nil)
		}),
		"@qm-pairkey": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if recursiveAlias(ctx, r.O1) {
				return
			}
			r.EnsureU()["key"] = extractKey(r.O1, anchors)
		}),
		"@qm-implicit-null-pair": tabnas.AltAction(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if recursiveAlias(ctx, r.O1) {
				return
			}
			key := extractKey(r.O1, anchors)
			r.EnsureU()["key"] = key
			storeMember(r, ctx, formatKey(key), nil)
		}),
	}

	// Parse the embedded grammar text and build a GrammarSpec.
	parser := jsonic.Make()
	parsed, err := parser.Parse(grammarText)
	if err != nil {
		panic(fmt.Sprintf("yaml: failed to parse grammar text: %v", err))
	}
	parsedMap, ok := asStringMap(parsed)
	if !ok {
		panic(fmt.Sprintf("yaml: grammar text did not parse to a map: %T", parsed))
	}
	gs := &tabnas.GrammarSpec{Ref: refs}
	if ruleMap, ok := asStringMap(parsedMap["rule"]); ok {
		gs.Rule = mapToGrammarRules(ruleMap)
	}
	if err := j.Grammar(gs); err != nil {
		panic(fmt.Sprintf("yaml: failed to apply grammar: %v", err))
	}

	// ===== State handlers (bo/ao/bc/ac) — kept in code for closure capture =====

	// val rule: claim pending anchors (ao), handle empty (bc), resolve
	// aliases and record anchors (ac). jsonic's before-close takes a
	// child's value from the child alone (`r.Child.Node`), as childNode
	// does.
	j.Rule("val", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddAO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if len(*pendingAnchors) > 0 {
				anchorsCopy := make([]anchorInfo, len(*pendingAnchors))
				copy(anchorsCopy, *pendingAnchors)
				r.EnsureU()["yamlAnchors"] = anchorsCopy
				r.EnsureU()["yamlAnchorOpenNode"] = r.Node
				*pendingAnchors = (*pendingAnchors)[:0]
				for _, anchor := range anchorsCopy {
					(*openAnchors)[anchor.name]++
				}
				// The lists inside the anchored value are kept, behind a
				// stream that empties them, until the anchor is recorded at
				// this val's close (holdPruning).
				holdPruning(ctx, 1)
				nameAnchors(r, anchorsCopy, r.Node)
			}
		})
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if _, ok := r.U["yamlEmpty"]; ok {
				r.Node = tabnas.Undefined
			}
		})
		rs.AddAC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if m, ok := r.Node.(map[string]any); ok {
				if alias, ok := m["__yamlAlias"].(string); ok {
					if (*openAnchors)[alias] > 0 {
						// The alias's own token: this val's, or its indent
						// child's when the alias stands on the line after
						// its key.
						tkn := r.O0
						if n, ok := aliasMarker(tkn.Val); !ok || n != alias {
							if c := r.Child; c != nil && c != tabnas.NoRule && c.O0 != nil {
								if n, ok := aliasMarker(c.O0.Val); ok && n == alias {
									tkn = c.O0
								}
							}
						}
						failAt(ctx, tkn, "yaml_recursive_alias")
						return
					}
					// `rule.node = anchors[name]`, with no test that
					// the anchor is there: an alias to a name the
					// document never anchored reads as the absent
					// value, which is null. Keeping the marker instead
					// publishes this plugin's own bookkeeping as the
					// parse result, so `b: *nope` handed a caller
					// `{"__yamlAlias":"nope"}`, a map the document does
					// not contain and no other runtime produces.
					val, exists := anchors[alias]
					switch v := val.(type) {
					case *tabnas.OrderedMap, tabnas.OrderedMap, map[string]any, []any:
						r.Node = deepCopy(v)
					default:
						if exists {
							r.Node = val
						} else {
							// `undefined`, which the engine drops from a
							// list and reads as null in a map, rather
							// than a Go nil, which a list would keep.
							r.Node = tabnas.Undefined
						}
					}
				}
			}
			if anchorList, ok := r.U["yamlAnchors"]; ok {
				anchorsSlice, ok := anchorList.([]anchorInfo)
				if ok {
					for _, anchor := range anchorsSlice {
						// An inline anchor that named a scalar keeps that
						// scalar: the container this val ended up holding
						// belongs to a later, deeper value. Mirrors the
						// canonical guard, which reads a val that opened on
						// a container (`x: &a !!map` and the mapping on the
						// next lines) as the anchor's node.
						if anchor.inline && openedOnScalar(r.U["yamlAnchorOpenNode"]) && isContainer(r.Node) {
							continue
						}
						val := r.Node
						switch v := val.(type) {
						case *tabnas.OrderedMap, tabnas.OrderedMap, map[string]any, []any:
							val = deepCopy(v)
						}
						anchors[anchor.name] = val
					}
					// The node has closed: an alias after it names a
					// finished node.
					for _, anchor := range anchorsSlice {
						if (*openAnchors)[anchor.name] > 1 {
							(*openAnchors)[anchor.name]--
						} else {
							delete(*openAnchors, anchor.name)
						}
					}
				}
				// Recorded: the hold this val raised at its open is released.
				holdPruning(ctx, -1)
			}
		})
	})

	j.Rule("indent", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if node := childNode(r); !tabnas.IsUndefined(node) {
				r.Node = node
			}
		})
	})

	// pushBack keeps the replaced-rule (rotation) chain in sync so the
	// parent rule always sees the latest slice through r.Parent.Child.Node.
	// Go's append may reallocate the backing array, so a rotated element
	// bc that appends to its own r.Node would leave the original
	// yamlBlockList head's Node (which the parent val reads as r.Child.Node)
	// stale — only the first element would survive. Unlike JS arrays, which
	// alias by reference, Go needs this explicit write-back. Mirrors the
	// jsonic Go grammar's CSV pushBack.
	pushBack := func(r *tabnas.Rule) {
		if r.Parent != nil && r.Parent != tabnas.NoRule &&
			r.Parent.Child != nil && r.Parent.Child != tabnas.NoRule {
			r.Parent.Child.Node = r.Node
		}
	}

	j.Rule("yamlBlockList", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.Node = make([]any, 0)
			r.EnsureK()["yamlBlockArr"] = r.Node
			r.EnsureK()["yamlListIn"] = r.N["in"]
		})
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			val := childNode(r)
			if tabnas.IsUndefined(val) {
				val = nil
			}
			if arr, ok := r.K["yamlBlockArr"].([]any); ok {
				arr = append(arr, val)
				r.EnsureK()["yamlBlockArr"] = arr
				r.Node = arr
				pushBack(r)
			}
		})
	})

	j.Rule("yamlBlockElem", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.Node = r.K["yamlBlockArr"]
		})
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			val := childNode(r)
			if tabnas.IsUndefined(val) {
				val = nil
			}
			if arr, ok := r.K["yamlBlockArr"].([]any); ok {
				arr = append(arr, val)
				r.EnsureK()["yamlBlockArr"] = arr
				r.Node = arr
				pushBack(r)
			}
		})
	})

	j.Rule("list", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			r.EnsureK()["yamlListIn"] = r.N["in"]
			// OWN the node-append phase for an indented YAML block sequence.
			//
			// jsonic's @array$ only allocates the list's array on the flow
			// `[` (#OS) open alt; @list-bo only allocates for a top-level
			// implicit comma/space list (prev.u.implist). A block sequence
			// nested deeper than its map key reaches `list` a third way —
			// the indent rule's #EL alt does `p: list` with no #OS — so
			// neither builder runs and r.Node stays the inherited parent
			// container (the map). jsonic's @elem-bc/replace then pushes onto
			// that map: in Go the type assertion fails and every element is
			// silently dropped. Allocate the array here so the push lands in
			// a real list. Only the indent path needs this: a flow `[...]`
			// list is pushed by `val` (parent=val) and gets its array from
			// @array$, so it is left untouched.
			if r.Parent != nil && r.Parent != tabnas.NoRule &&
				r.Parent.Name == "indent" {
				r.Node = []any{}
			}
		})
		// An implicit list (`"a" "b"`, a block scalar and the text after
		// it, a stream of JSON objects) replaced the val that read its
		// first value, and jsonic's before-open handed that val the list it
		// promoted the value into (`r.Prev.Node = r.Node`). The elements
		// grow the list through `r.Parent.Node`, this rule's own, so the
		// val, which the rule that pushed it reads (childNode), still holds
		// the one-element header. Once the last element is in, the val
		// takes the whole list, as the canonical port's val holds it by
		// reference all along. Under a bounded rule history `r.Prev` is
		// the snapshot of the val that its pusher holds as its child, and
		// the engine carries the write to the val itself.
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			prev := r.Prev
			if prev == nil || prev == tabnas.NoRule || prev.U["implist"] != true || tabnas.IsUndefined(r.Node) {
				return
			}
			prev.Node = r.Node
		})
	})

	// A quoted `<<` key is an ordinary key: YAML resolves only a plain
	// `<<` to the merge key (the merge type is YAML 1.1's, and a quoted
	// scalar is always a string). The pair notes a quoted one, a string
	// token (after the `?` of an explicit key in a flow mapping), on the
	// mapping's node, which every pair of a mapping shares, and the map
	// leaves that node unmerged. Mirrors the pair rule in src/yaml.ts.
	//
	// A plain `<<` holds a streaming host's pruning (holdPruning) from its
	// pair's open to its close: the map's AC merges the sources the `<<`
	// value lists, and a sequence of them, emptied behind the stream when
	// its rule closed, would merge nothing.
	j.Rule("pair", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddAO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			keyTkn := r.O0
			if keyTkn != nil && keyTkn.Tin == QM {
				keyTkn = r.O1
			}
			if recursiveAlias(ctx, keyTkn) {
				return
			}
			if keyTkn == nil || keyTkn.Tin == ST || r.U["key"] != "<<" {
				return
			}
			r.EnsureU()["yamlMergeHold"] = true
			holdPruning(ctx, 1)
		})
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			keyTkn := r.O0
			if keyTkn.Tin == QM {
				keyTkn = r.O1
			}
			if keyTkn.Tin != ST || r.U["key"] != "<<" {
				return
			}
			if om, ok := r.Node.(*tabnas.OrderedMap); ok {
				literalMergeKey[om] = true
			}
		})
		rs.AddAC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if held, _ := r.U["yamlMergeHold"].(bool); held {
				r.U["yamlMergeHold"] = false
				holdPruning(ctx, -1)
			}
		})
	})

	j.Rule("map", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if _, ok := r.N["in"]; !ok {
				// No indent token came before this mapping: it is a
				// document's root, or a flow mapping. A root block mapping
				// stands at the column of its first key, which need not be
				// 0 (YAML 1.2.2, 9.1.1: a document's root node is indented
				// by -1, so any column is deeper). Read as 0, the second
				// pair of `  a: 1` then `  b: 2` was a deeper indent with
				// nothing to open, and the parse failed.
				r.EnsureN()["in"] = firstKeyColumn(ys, ctx, TX, NR, ST, VL)
			}
			r.EnsureK()["yamlIn"] = r.N["in"]
		})
		rs.AddAC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if om, ok := r.Node.(*tabnas.OrderedMap); ok && literalMergeKey[om] {
				delete(literalMergeKey, om)
				return
			}
			// Each key a merge brings is named in the map's counters as
			// `<<key`, whose value is the number of the source it came
			// from, so the map's close pass names every key it merged and
			// where it took it: a host that reads the rule passes (YAML's
			// transducer part) writes those members of those sources, and
			// no other, as the mapping's last. Mirrors mergeMember in
			// src/yaml.ts.
			for _, m := range applyMergeKeys(r.Node) {
				r.EnsureN()["<<"+m.key] = m.source
			}
		})
	})

	// yamlElemMap only makes the map: its open alternate hands every pair,
	// the first included, to yamlElemPair (see yaml-grammar.jsonic), so it
	// never reaches a close phase and stores nothing itself.
	j.Rule("yamlElemMap", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBO(func(r *tabnas.Rule, ctx *tabnas.Context) {
			// Build inline/flow element mappings as insertion-ordered maps
			// so they preserve source key order, matching the block-mapping
			// path (jsonic core now yields *OrderedMap) and the TS engine.
			r.Node = tabnas.NewOrderedMap()
		})
	})

	// yamlElemPair stores each pair into the shared map.
	j.Rule("yamlElemPair", func(rs *tabnas.RuleSpec, _ *tabnas.Parser) {
		rs.AddBC(func(r *tabnas.Rule, ctx *tabnas.Context) {
			if key := r.U["key"]; key != nil {
				if _, ok := r.Node.(*tabnas.OrderedMap); ok {
					val := childNode(r)
					if tabnas.IsUndefined(val) {
						val = nil
					}
					storeMember(r, ctx, formatKey(key), val)
				}
			}
		})
	})
}

// aliasMarker is the anchor name an alias's marker names, when v is one:
// the value an alias's token carries while its anchor's node is not
// recorded yet.
func aliasMarker(v any) (string, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	name, ok := m["__yamlAlias"].(string)
	return name, ok
}

// failAt fails the parse at a copy of tkn, with the error code why: the
// parse loop raises the error a rule's action or handler sets.
func failAt(ctx *tabnas.Context, tkn *tabnas.Token, why string) {
	bad := *tkn
	bad.Err = why
	bad.Why = why
	ctx.ParseErr = &bad
}

// firstKeyColumn is the column of the token a mapping opens on, when that
// token is a key and its node is the first thing on its line, and 0
// otherwise: a flow mapping's brace, or a key that follows something on
// its line (`--- a: 1`), keeps the indent of 0 it always had. The key's
// node starts at its properties, so `  &x a: 1` stands at 2 as `  a: 1`
// does. Mirrors firstKeyColumn in src/yaml.ts.
func firstKeyColumn(ys *yamlSource, ctx *tabnas.Context, TX, NR, ST, VL tabnas.Tin) int {
	tkn := ctx.T0
	if tkn == nil || !(tkn.Tin == TX || tkn.Tin == NR || tkn.Tin == ST || tkn.Tin == VL) {
		return 0
	}
	ys.outside(ctx.Lex)
	at := tkn.SI
	li := ys.lineStart(at)
	if li == 0 && ys.bomAtStart() {
		li = len(bomText)
	}
	i := li
	for i < at && ys.b(i) == ' ' {
		i++
	}
	col := i - li
	for i < at && (ys.b(i) == '&' || ys.b(i) == '!') {
		for i < at && ys.b(i) != ' ' && ys.b(i) != '\t' {
			i++
		}
		for i < at && (ys.b(i) == ' ' || ys.b(i) == '\t') {
			i++
		}
	}
	if i == at {
		return col
	}
	return 0
}

// mapToGrammarRules converts a parsed rule map into typed GrammarRuleSpec map.
func mapToGrammarRules(ruleMap map[string]any) map[string]*tabnas.GrammarRuleSpec {
	rules := make(map[string]*tabnas.GrammarRuleSpec, len(ruleMap))
	for name, v := range ruleMap {
		rm, ok := asStringMap(v)
		if !ok {
			continue
		}
		spec := &tabnas.GrammarRuleSpec{}
		if open, ok := rm["open"]; ok {
			spec.Open = parseGrammarAltsOrSpec(open)
		}
		if close, ok := rm["close"]; ok {
			spec.Close = parseGrammarAltsOrSpec(close)
		}
		rules[name] = spec
	}
	return rules
}

// parseGrammarAltsOrSpec converts parsed JSON-like values into either
// []*GrammarAltSpec or *GrammarAltListSpec depending on shape.
func parseGrammarAltsOrSpec(v any) any {
	switch v.(type) {
	case []any:
		return mapsToAlts(v.([]any))
	}
	val, ok := asStringMap(v)
	if !ok {
		return nil
	}
	alts, _ := val["alts"].([]any)
	spec := &tabnas.GrammarAltListSpec{Alts: mapsToAlts(alts)}
	if inj, ok := asStringMap(val["inject"]); ok {
		spec.Inject = &tabnas.GrammarInjectSpec{}
		if app, ok := inj["append"].(bool); ok {
			spec.Inject.Append = app
		}
		if del, ok := inj["delete"].([]any); ok {
			for _, d := range del {
				if n, ok := toInt(d); ok {
					spec.Inject.Delete = append(spec.Inject.Delete, n)
				}
			}
		}
		if mv, ok := inj["move"].([]any); ok {
			for _, m := range mv {
				if n, ok := toInt(m); ok {
					spec.Inject.Move = append(spec.Inject.Move, n)
				}
			}
		}
	}
	return spec
}

// mapsToAlts converts an []any of parsed alt maps into []*GrammarAltSpec.
func mapsToAlts(list []any) []*tabnas.GrammarAltSpec {
	out := make([]*tabnas.GrammarAltSpec, 0, len(list))
	for _, item := range list {
		m, ok := asStringMap(item)
		if !ok {
			continue
		}
		a := &tabnas.GrammarAltSpec{}
		if s, ok := m["s"]; ok {
			a.S = normalizeS(s)
		}
		if p, ok := m["p"].(string); ok {
			a.P = p
		}
		if r, ok := m["r"].(string); ok {
			a.R = r
		}
		if b, ok := toInt(m["b"]); ok {
			a.B = b
		}
		if c, ok := m["c"].(string); ok {
			a.C = c
		}
		if a2, ok := m["a"].(string); ok {
			a.A = a2
		}
		if g, ok := m["g"].(string); ok {
			a.G = g
		}
		if u, ok := asStringMap(m["u"]); ok {
			a.U = u
		}
		if k, ok := asStringMap(m["k"]); ok {
			a.K = k
		}
		if n, ok := asStringMap(m["n"]); ok {
			a.N = make(map[string]int, len(n))
			for nk, nv := range n {
				if ni, ok := toInt(nv); ok {
					a.N[nk] = ni
				}
			}
		}
		out = append(out, a)
	}
	return out
}

// normalizeS converts a parsed S field to a form accepted by resolveTokenField
// (string or []string). Parsed YAML-ish text yields []any for arrays; convert
// those into []string so token-name resolution runs.
func normalizeS(s any) any {
	switch v := s.(type) {
	case string:
		return v
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return s
}

// toInt converts an any value to int.
func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}
