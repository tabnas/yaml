// Copyright (c) 2026 Richard Rodger and other contributors, MIT License

package tabnasyaml

// A parser gives a parse the same answer whatever else it is parsing.
//
// A parser is built once and kept: building one reads the grammar's text,
// which costs more than a parse does (perf_test.go), so Parse keeps one
// for the whole process and a host keeps the one MakeJsonic gave it. What
// a parse works with (the anchors, the tokens owed, the stream's
// documents, the source as the scans read it) is therefore the parse's
// own, kept in its context (yamlParse, state.go), and not the parser's.
// It was once the parser's, cleared on a parse's first lexer call: a parse
// begun before another had ended took that one's state from under it, and
// a well-formed document was refused, or read as another value.
//
// Three tests hold it, each over every text this repository has, as
// reading_test.go's are: the fixture rows with their options, the cases of
// the YAML Test Suite and the inputs of the YAML Test Schema. Each text is
// parsed once alone, on the parser kept for its options, and must then
// read the same:
//
//  1. with another parse begun and ended, on the same parser, after a
//     token of it: after every token of a text given whole, and after
//     some of one read from a reader. That needs no second goroutine, so
//     it fails the same way every time: a lex subscriber runs after each
//     token, and this one parses a document of its own.
//  2. on several goroutines at once, whole and from a reader, through the
//     parser and through Parse.
//  3. as one of the first things a new parser parses, with other
//     goroutines parsing on it from the start.
//
// Run with -race, as .github/workflows/go-race.yml runs the suite, the
// second and third also hold that no parse writes what another reads.
//
// A fourth holds the one lexer that is no parse's, one driven by hand,
// whose state the plugin keeps for it: parses on the same parser take
// nothing from it.

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tabnas "github.com/tabnas/parser/go"
)

// sharedText is one text, the parser kept for its options, and what it
// reads as on that parser alone.
type sharedText struct {
	at, text string
	opts     YamlOptions
	j        *tabnas.Tabnas
	alone    string
}

// sharedTexts is every text (readingTexts), each with the parser kept for
// its options, as a host keeps the one MakeJsonic gave it, and what it
// reads as there alone. The parsers are returned too, one for each set of
// options.
func sharedTexts(t *testing.T) ([]sharedText, []*tabnas.Tabnas) {
	t.Helper()
	kept := map[YamlOptions]*tabnas.Tabnas{}
	var parsers []*tabnas.Tabnas
	var texts []sharedText
	for _, rt := range readingTexts(t) {
		opts := YamlOptions{}
		for name, v := range rt.opts {
			ok := false
			switch name {
			case "meta":
				opts.Meta, ok = v.(bool)
			case "schema":
				opts.Schema, ok = v.(string)
			}
			if !ok {
				t.Fatalf("%s: option %s: %v is not one MakeJsonic takes", rt.at, name, v)
			}
		}
		j := kept[opts]
		if j == nil {
			j = MakeJsonic(opts)
			kept[opts] = j
			parsers = append(parsers, j)
		}
		texts = append(texts, sharedText{
			at: rt.at, text: rt.text, opts: opts, j: j, alone: shown(j.Parse(rt.text)),
		})
	}
	// The texts are all there, and so are the options they are read with:
	// a property held over a truncated set is held over less than it says.
	if len(texts) <= 1400 || len(parsers) < 3 {
		t.Fatalf("only %d texts on %d parsers", len(texts), len(parsers))
	}
	return texts, parsers
}

// inside is the document a parse is interrupted with. It is short, since
// it is parsed once for each token of every text, and uses each part of a
// parse's state, so that it would leave something in any part a parser
// still shared: a %TAG handle and a tag that uses it, anchors and their
// aliases, one of them to a node of the document before, a flow
// collection, an explicit key, a quoted merge key, a number with a colon,
// and a second document.
const inside = "%TAG !e! tag:example.com,2000:\n" +
	"--- !e!doc\n" +
	"&a k: &b [1, {x: 2}]\n" +
	"? q\n" +
	": *b\n" +
	"\"<<\": *b\n" +
	"t: 1:2\n" +
	"---\n" +
	"*a\n"

// wrongs gathers what the parses of a test got wrong, from any goroutine:
// how many, and the first few in full.
type wrongs struct {
	n     atomic.Int64
	mu    sync.Mutex
	first []string
}

func (w *wrongs) add(format string, args ...any) {
	if w.n.Add(1) > 5 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.first = append(w.first, fmt.Sprintf(format, args...))
}

func (w *wrongs) report(t *testing.T, of int) {
	t.Helper()
	for _, line := range w.first {
		t.Error(line)
	}
	if n := w.n.Load(); n > 0 {
		t.Errorf("%d of %d parses read another way", n, of)
	}
}

// TestParseInsideAParse: every text reads as it does alone with another
// parse begun and ended, on the same parser, after a token of it, and
// that parse reads as it does alone too.
//
// A text given whole is interrupted after every token. One read from a
// reader, which is cut a window at a time and so keeps more of its own
// between tokens, is interrupted after some: at most fromReaderMost of
// them, spread over the text. The parse inside is whole and from a reader
// by turns.
func TestParseInsideAParse(t *testing.T) {
	texts, parsers := sharedTexts(t)

	var bad wrongs
	// How many tokens the parse under way has given, and after which of
	// them it is interrupted: every every-th, none while every is 0. The
	// parse inside has tokens of its own, which interrupt nothing (deep).
	given, every, deep := 0, 0, false
	inner := 0
	for _, j := range parsers {
		alone := shown(j.Parse(inside))
		j.Sub(func(_ *tabnas.Token, _ *tabnas.Rule, _ *tabnas.Context) {
			if deep {
				return
			}
			given++
			if every == 0 || given%every != 0 {
				return
			}
			deep = true
			var got string
			if inner%2 == 0 {
				got = shown(j.Parse(inside))
			} else {
				got = shown(j.ParseReader(&pieces{text: []byte(inside), size: 7}))
			}
			deep = false
			inner++
			if got != alone {
				bad.add("the parse inside:\n  alone:  %s\n  inside: %s", clip(alone), clip(got))
			}
		}, nil)
	}

	const fromReaderMost = 4
	outer := 0
	for _, tx := range texts {
		// Whole, counting its tokens, which says how far apart the
		// interruptions of the read from a reader are.
		given, every = 0, 1
		if got := shown(tx.j.Parse(tx.text)); got != tx.alone {
			bad.add("%s: %q, interrupted:\n  alone:       %s\n  interrupted: %s",
				tx.at, clip(tx.text), clip(tx.alone), clip(got))
		}
		given, every = 0, given/fromReaderMost+1
		if got := shown(tx.j.ParseReader(&pieces{text: []byte(tx.text), size: 64})); got != tx.alone {
			bad.add("%s: %q, from a reader, interrupted:\n  alone:       %s\n  interrupted: %s",
				tx.at, clip(tx.text), clip(tx.alone), clip(got))
		}
		outer += 2
	}
	every = 0

	bad.report(t, outer+inner)
	t.Logf("%d texts, %d parses, %d more inside them (100%%)", len(texts), outer, inner)
	// The interruptions happened: a text has ten tokens or so.
	if inner < 10*len(texts) {
		t.Errorf("only %d parses inside %d", inner, outer)
	}
}

// atOnce is how many goroutines parse at once.
const atOnce = 8

// TestParsesAtOnce: every text reads as it does alone while other
// goroutines parse other texts on the same parser: whole, from a reader,
// and, for a text read without options, through Parse, whose parser is
// the process's.
func TestParsesAtOnce(t *testing.T) {
	texts, _ := sharedTexts(t)

	var bad wrongs
	var parses atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < atOnce; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// Each begins a different way into the texts, so that the
			// parses under way together are of different documents.
			from := w * len(texts) / atOnce
			n := 0
			for k := range texts {
				tx := texts[(from+k)%len(texts)]
				if got := shown(tx.j.Parse(tx.text)); got != tx.alone {
					bad.add("%s: %q, with others parsing:\n  alone:  %s\n  shared: %s",
						tx.at, clip(tx.text), clip(tx.alone), clip(got))
				}
				n++
				// From a reader and through Parse, each on some of the
				// goroutines: the others go on with whole texts.
				if w%2 == 1 {
					got := shown(tx.j.ParseReader(&pieces{text: []byte(tx.text), size: 64}))
					if got != tx.alone {
						bad.add("%s: %q, from a reader, with others parsing:\n  alone:  %s\n  shared: %s",
							tx.at, clip(tx.text), clip(tx.alone), clip(got))
					}
					n++
				}
				if w%4 < 2 && tx.opts == (YamlOptions{}) {
					if got := shown(Parse(tx.text)); got != tx.alone {
						bad.add("%s: %q, through Parse, with others parsing:\n  alone: %s\n  Parse: %s",
							tx.at, clip(tx.text), clip(tx.alone), clip(got))
					}
					n++
				}
			}
			parses.Add(int64(n))
		}(w)
	}
	wg.Wait()

	n := int(parses.Load())
	bad.report(t, n)
	t.Logf("%d texts on %d goroutines, %d parses (100%%)", len(texts), atOnce, n)
	// Each goroutine parses every text, and half of them twice.
	if n < atOnce*len(texts)*3/2 {
		t.Errorf("only %d parses over %d texts", n, len(texts))
	}
}

// TestFirstParsesAtOnce: what a parser builds on its first parse, it
// builds for one parse at a time or for all. A parser new for the test
// reads each of some texts as the kept one does, the first parse each
// goroutine makes on it being among the first it makes at all.
func TestFirstParsesAtOnce(t *testing.T) {
	texts, _ := sharedTexts(t)
	var plain []sharedText
	for _, tx := range texts {
		if tx.opts == (YamlOptions{}) {
			plain = append(plain, tx)
		}
	}

	var bad wrongs
	var parses atomic.Int64
	const parsers, each = 24, 12
	for p := 0; p < parsers; p++ {
		j := MakeJsonic()
		var begin, wg sync.WaitGroup
		begin.Add(1)
		for w := 0; w < atOnce; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				begin.Wait()
				for k := 0; k < each; k++ {
					// A stride that takes the parsers through the texts.
					tx := plain[(p*atOnce*each+w*each+k)*37%len(plain)]
					if got := shown(j.Parse(tx.text)); got != tx.alone {
						bad.add("%s: %q, on a new parser, with others parsing:\n  alone: %s\n  new:   %s",
							tx.at, clip(tx.text), clip(tx.alone), clip(got))
					}
				}
				parses.Add(each)
			}(w)
		}
		begin.Done()
		wg.Wait()
	}

	n := int(parses.Load())
	bad.report(t, n)
	t.Logf("%d new parsers, %d goroutines on each, %d parses (100%%)", parsers, atOnce, n)
}

// handTokens drives a lexer of j's by hand over src, to its end, and
// answers its tokens, calling between after each.
func handTokens(t *testing.T, j *tabnas.Tabnas, src string, between func()) []string {
	t.Helper()
	lex := tabnas.NewLex(src, j.Config())
	var out []string
	for len(out) < 200 {
		tkn := lex.Next()
		out = append(out, fmt.Sprintf("%s %q %s", tkn.Name, tkn.Src, canonical(tkn.Val)))
		if tkn.Name == "#ZZ" || tkn.Name == "#BD" {
			return out
		}
		between()
	}
	t.Fatalf("%q: no end in %d tokens", src, len(out))
	return nil
}

// TestALexerDrivenByHandKeepsItsState: a lexer made with tabnas.NewLex is
// no parse's, and has no context to keep its state in, so the plugin keeps
// it (stateOf in yaml.go). Parses on the same parser, one after each of
// its tokens, take nothing from it, and the next lexer driven by hand
// begins with nothing of it.
func TestALexerDrivenByHandKeepsItsState(t *testing.T) {
	j := MakeJsonic()
	const src = "a: &x 1\nb: [*x, y]\n? k\n: *x\n"

	alone := handTokens(t, j, src, func() {})
	// The lexer gives an alias to a scalar the text of the value, from the
	// anchors it keeps.
	resolved := 0
	for _, tkn := range alone {
		if tkn == `#TX "*x" "1"` {
			resolved++
		}
	}
	if resolved != 2 || !strings.HasPrefix(alone[len(alone)-1], "#ZZ ") {
		t.Fatalf("%q by hand:\n  %s", src, strings.Join(alone, "\n  "))
	}

	insideAlone := shown(j.Parse(inside))
	parses := 0
	got := handTokens(t, j, src, func() {
		parses++
		if in := shown(j.Parse(inside)); in != insideAlone {
			t.Errorf("the parse between tokens:\n  alone:   %s\n  between: %s", clip(insideAlone), clip(in))
		}
	})
	if strings.Join(got, "\n") != strings.Join(alone, "\n") {
		t.Errorf("%q by hand, with a parse after each token:\n  alone:\n    %s\n  with parses:\n    %s",
			src, strings.Join(alone, "\n    "), strings.Join(got, "\n    "))
	}
	if parses < 10 {
		t.Errorf("only %d parses between tokens", parses)
	}

	// The anchor x was the last lexer's: to the next it is not declared,
	// on this parser as on a new one, and the alias is no token.
	const after = "c: *x\n"
	next := strings.Join(handTokens(t, j, after, func() {}), "\n    ")
	fresh := strings.Join(handTokens(t, MakeJsonic(), after, func() {}), "\n    ")
	if next != fresh || strings.Contains(next, `"*x"`) {
		t.Errorf("%q by hand:\n  after another:\n    %s\n  on a new parser:\n    %s", after, next, fresh)
	}
}
