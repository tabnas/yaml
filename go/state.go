package tabnasyaml

import (
	tabnas "github.com/tabnas/parser/go"
)

// yamlParse is what one parse works with: the anchors, the tokens owed,
// the tag handles, the flow scan, the stream's documents and the source
// as the scans read it.
//
// It is the parse's own. The engine makes a context for each parse, and
// hands it to a rule's handlers and, as lex.Ctx, to the lexer's; a parse's
// state is kept in that context's bag (parseOf), made by whichever of the
// plugin's functions the parse reaches first. So a parser keeps nothing
// from one parse to the next, and the parses of one parser, at once on
// several goroutines or one begun inside another, each work with their
// own: a parser is safe to share, as Parse shares one with the whole
// process.
//
// The canonical TypeScript keeps the same state as variables the plugin
// closes over, reset on a parse's first lexer call, which is sound where
// one parse runs at a time. This port once did the same, and a parse begun
// before another had ended took that one's state from under it. The Rust
// port keeps the state in the same bag, a key for each part
// (rs/src/state.rs).
type yamlParse struct {
	// Set by the matcher's first call of the parse, which begins the
	// source (yamlSource.reset).
	begun bool
	// The lexer a state made for one driven by hand belongs to (stateOf in
	// yaml.go); nil in a parse.
	lex *tabnas.Lex

	// Anchor name to its recorded value.
	anchors map[string]any
	// The anchors the next val claims.
	pendingAnchors []anchorInfo
	// Every anchor name the lexer has passed, so an alias can be checked
	// against YAML's rule that its anchor occurs before it. The anchors map
	// cannot answer that: a value is recorded only when its node closes, so
	// `&a [*a]` names an anchor that occurs before it but is not recorded yet.
	declaredAnchors map[string]bool
	// The anchors whose node is open: claimed by a val that has not closed
	// yet, each with how many such vals hold it. An alias to one of them is
	// inside the node it names (`&a [*a]`), and names a node that would
	// hold itself. The anchors map records a node only when it closes, so
	// the alias once read as nothing, a null where the document has a value.
	openAnchors map[string]int
	// A #CL owed to the explicit-key handler, and the tokens it queued.
	pendingExplicitCL bool
	pendingTokens     []*tabnas.Token
	// %TAG handle to prefix.
	tagHandles map[string]string
	// Flag to tell the number matcher to skip, so TextCheck handles the value.
	skipNumberMatch bool
	// Incremental flow-context cache shared between yamlMatcher and
	// handlePlainScalar: flowState is &flow.
	flowState *flowScanState
	flow      flowScanState
	// Stream-rule accumulators.
	streamDocs    []any
	streamMeta    []*DocMeta
	streamCurMeta *DocMeta
	// The mapping nodes whose `<<` key was quoted, which is then an
	// ordinary key and not the merge key (mirrors literalMergeKey in
	// src/yaml.ts).
	literalMergeKey map[*tabnas.OrderedMap]bool
	// Set when the source holds nothing to read: the end is every token
	// after the one null it reads as.
	blankSource bool

	// The source as the matcher and the text check read it, through the
	// lexer's window in a parse from a reader (source.go): ys is &source.
	ys     *yamlSource
	source yamlSource
	// The state a cut begins with, kept so that a cut the engine makes
	// again over a wider window begins from it again (yamlSource.begin).
	cutPending    int
	cutTokens     []*tabnas.Token
	cutExplicitCL bool
	cutSkipNumber bool
	cutFlow       flowScanState
}

// parseKey is the key of a parse's state in its context's bag.
const parseKey = "yaml"

// newYamlParse is the state a parse begins with.
func newYamlParse() *yamlParse {
	st := &yamlParse{
		anchors:         make(map[string]any),
		declaredAnchors: make(map[string]bool),
		openAnchors:     make(map[string]int),
		tagHandles:      make(map[string]string),
		literalMergeKey: make(map[*tabnas.OrderedMap]bool),
	}
	st.flowState = &st.flow
	st.ys = &st.source
	st.ys.saveHook = st.saveCut
	st.ys.restoreHook = st.restoreCut
	return st
}

// parseOf is the state of the parse ctx is the context of, made on the
// parse's first call here.
func parseOf(ctx *tabnas.Context) *yamlParse {
	if st, ok := ctx.U[parseKey].(*yamlParse); ok {
		return st
	}
	st := newYamlParse()
	if ctx.U == nil {
		ctx.U = map[string]any{}
	}
	ctx.U[parseKey] = st
	return st
}

// saveCut keeps the state a cut begins with (yamlSource.save).
func (st *yamlParse) saveCut() {
	st.cutPending = len(st.pendingAnchors)
	st.cutTokens = st.pendingTokens
	st.cutExplicitCL = st.pendingExplicitCL
	st.cutSkipNumber = st.skipNumberMatch
	st.cutFlow = *st.flowState
}

// restoreCut gives a cut made again the state it first began with
// (yamlSource.restore).
func (st *yamlParse) restoreCut() {
	st.pendingAnchors = st.pendingAnchors[:st.cutPending]
	st.pendingTokens = st.cutTokens
	st.pendingExplicitCL = st.cutExplicitCL
	st.skipNumberMatch = st.cutSkipNumber
	*st.flowState = st.cutFlow
}
