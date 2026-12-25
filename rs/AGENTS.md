# Agents Guide: rs/

The Rust port of the canonical TypeScript in [`../ts`](../ts). Read
[`../AGENTS.md`](../AGENTS.md) first: it holds the cross-runtime rules,
and this file only covers what is specific to this crate.

## Layout

| Path | |
|---|---|
| `src/lib.rs` | the option struct, the embedded grammar, every closure the grammar names, the `stream` rule, the rule lifecycle wiring, `yaml`, `plugin`, `make`, `make_with`, `parse`, `VERSION`, and the translation parts `manifest_text`, `render_text` and the transducer `translate()` carries, `include_str!`s of the copies in `translate/` |
| `translate/` | the crate's copies of `../tabnas.plugin.json` (as `manifest.json`), `../alchemy/render.alc` and `../alchemy/transduce.alc`, which a packaged crate needs, written by `npm run embed` in `../ts`; `tests/translate_test.rs` holds them to the files |
| `src/lex.rs` | the YAML lexer matcher: indentation, block sequence markers, document frames, anchors, aliases, tags, explicit keys, both quoted forms, flow punctuation |
| `src/text.rs` | what the canonical port puts in `options.text.check`: block scalars and plain scalars, plus the typed-tag handler `lex.rs` calls |
| `src/state.rs` | the per-parse state, in the context's `u` bag |
| `src/source.rs` | the source as the matcher and the text check read it, by source position: `Src`, the view every scan reads through, and `Kept`, the copy of the source a parse from a reader keeps (below) |
| `tests/parity_test.rs` | every `../test/spec/*.tsv` fixture through `tabnas_support::Runner`, plus a census of the files |
| `tests/yaml_test_suite_test.rs` | the whole vendored YAML Test Suite, its two ledgers and the bucket census |
| `tests/yaml_test.rs` | in-language behaviour, mirroring `ts/test/yaml.test.ts` and the two Go unit files |
| `tests/key_before_value_test.rs` | what a consumer following the rule events is told: each mapping member's key, on the open mapping, before its value's rule opens; mirrors `ts/test/key-before-value.test.ts` and `go/key_before_value_test.go` |
| `tests/parity_regression_test.rs` | the TypeScript/Go parity regressions captured from real OpenAPI and Swagger files |
| `tests/column_units_test.rs` | the fifteen error-column cases the other two runtimes assert |
| `tests/reading_test.rs` | over every fixture row, suite case and schema input: a text reads the same with its line breaks made `\r\n` or `\r`, every refusal stands where its offset says, and `schema: core` changes plain scalars alone; twin of `ts/test/reading.test.ts` |
| `tests/untrusted_test.rs` | deep nesting, long input, unterminated constructs, control characters, odd Unicode |
| `tests/js_semantics_test.rs` | where JavaScript's whitespace, word characters and UTF-16 code units decide a parse; most rows are shared fixtures too, and the file records which canonical expression each answer comes from |
| `tests/divergence_test.rs` | every entry in `../DIVERGENCE.md` with a Rust column that a fixture cannot express, bar the pins in `tests/js_semantics_test.rs` and `tests/escape_window_test.rs` |
| `tests/escape_window_test.rs` | the fixed-width escape window: its width in UTF-16 units, the cursor after it, and the fold when it cuts an astral character |
| `tests/blank_predicates_test.rs` | the three canonical stops that take a space and not a tab, and which expression each stands for |
| `tests/undefined_test.rs` | the UNDEFINED against null divergence |
| `tests/grammar_test.rs` | the embedded grammar is still the file on disk, in all three runtimes |
| `tests/translate_test.rs` | the translation parts: the render the embedded manifest names is the one `render_text()` embeds, the transducer it names is the one `translate()` carries under the entry `yaml-transduce`, the embed it names is the one `translate()` carries (none, for YAML), the manifest's shapes and loss lines, and every render definition named `yaml-...` |
| `tests/perf_test.rs` | `parse` reuses its instance; parse time grows about linearly |
| `tests/window_test.rs` | a parse from a reader: `make()` declares `lex.window`; every fixture row, suite case and schema input, long tokens and a long document, from a reader as whole, under small windows too; and a reader read no further than the window needs |
| `tests/version_test.rs` | `Cargo.toml` == `VERSION` == `ts/package.json` == `go/yaml.go` |
| `tests/install_test.rs` | `README.md`'s install section names every sibling checkout the path-dependency closure reaches, and every crate a consumer lists |
| `tests/common/mod.rs` | shared helpers: the spec directory, the repository root, value conversion |
| `README.md` | the crate front page; its `rust` fences are doctests of this crate |

Crate `tabnas-yaml`, library `tabnas_yaml`. The engine (`tabnas`), the
jsonic grammar (`tabnas-jsonic`) and the fixture runner
(`tabnas-support`, dev only) are **path dependencies on sibling
checkouts** (`../../parser/rs`, `../../jsonic/rs`, `../../support/rs`),
and jsonic takes `../../json/rs` in turn. They are on crates.io, but the
committed manifest names them by path alone, so there is no registry
version to fall back on.

```bash
cargo build --all-targets
cargo test --all-targets && cargo test --doc
cargo clippy --all-targets --all-features -- -D warnings
cargo fmt
```

`make test-rs` from the repository root is the fast loop; `ci/rust/run.sh`
is the full gate and adds `fmt --check`, the sibling-checkout check, the
lockfile check and the MSRV pin.

## Per-parse state lives in the context

The TypeScript plugin closes over thirteen variables and resets them on
the first lexer call of a parse. That cannot be done here:
`Tabnas::parse` takes `&self` and the instance is `Send + Sync`, so
anything written during a parse has to belong to that parse. (Nor in Go,
where an instance is shared by goroutines: the Go port keeps them in its
context's bag too, as one struct, `go/state.go`.)

Every one of them lives in `Context::u` instead, under a `yaml` prefix,
through the accessors in `src/state.rs`: the anchors, the pending
anchors, the pending tokens, the `%TAG` handles, the stream's document
and metadata accumulators, and the incremental flow-depth cache. There
is nothing to reset, which is what
`reparsing_the_same_source_is_idempotent`,
`anchors_do_not_leak_between_parses` and
`the_default_parser_is_shared_across_threads` measure.

The bag holds engine `Value`s, so a pending token is stored as an object
and rebuilt on the way out (`lex::encode_token` and `decode_token`).

## A reader is read through the window

`make()` and `make_with()` declare `lex.window`, so `parse_reader` reads
a window of the source at a time. The scans read the source through
`source::Src`, by source position: the whole text, or from a reader the
copy `source::Kept` keeps in the bag, the text from the eighth-last line
break before the cursor to as far as the window has read, brought up to
the window at every cut and trimmed as the cursor moves on. A scan never
reads the source on: a read at the end of what has been read is noted,
and the matcher (or the text check) then asks the engine to cut the token
again over a wider window, by `Lexer::advance_chars` past its end, as the
engine's own matchers ask. The cut made again restores the bag's state
the first began with (`Kept::save`, `Kept::restore`, and the anchors set,
taken back from `state::UNDO`). The line breaks passed answer where a
line starts, and the flow colon's question (`source::Lines`) is answered
from the source as it went by, so no scan reads back further than the
lines kept.

## Rows and columns come from the offset

A token's row and column are the ones its offset gives: one more than the
line breaks before it (`\n`, `\r\n`, or `\r` by itself), and how many
characters it stands past its line's start, from 1. The canonical matcher
sets them from the offset wherever it cuts a token (`place` in
`ts/src/yaml.ts`); it once kept them up token by token, and they drifted
(a column too far after every `: `), and this port carried a virtual
cursor in the context bag to reproduce that drift, because
`@val-set-el-in` reads a block sequence's indent from `#EL`'s column.
With the columns exact the virtual cursor is gone. `Src::row_col` in
`src/source.rs` places a position, counting the line breaks `Lines` has
noted (`rows`, `cr`) and reading those between there and the position,
and `lex::ready` places every token, and every refusal, the plugin
builds. The decisions in `src/lex.rs` and `src/text.rs` still move a
`(position, row, column)` triple, of which only the position counts.

Tokens the engine's own matchers cut (a number, the end of the source)
are at the engine's cursor, which advances naturally and agrees with the
offset in all but two places: it does not count a `\r` by itself as a
row, and it counts a byte order mark as a column. `tests/reading_test.rs`
holds every refusal of every fixture row, suite case and schema input to
the place its offset gives. Where the two part is recorded: a number
after a quoted scalar or a closed flow collection, refused after a `\r`
by itself or on the first line after a byte order mark, reports the
engine's row and column (`../DIVERGENCE.md`, "A number the engine cuts
stands at the engine's cursor", pinned in `tests/divergence_test.rs`).
The engine's lexer gives a matcher no way to place its cursor, so the
repair is the engine's.

`Src::row_col` reads no more than the span between the position the
lines are noted up to and the position asked for: `Lines` counts the
line breaks passed (`rows`, `cr`) and the characters of the line it is
on (`line_chars`). Counted from the line's start for every token, one
long line took the square of its length, which
`one_long_line_parses_in_linear_time` in `tests/perf_test.rs` holds.

## The matcher chain after a cursor move

Both engines dispatch their lexer's matcher chain on the FIRST character
of a call. A plugin matcher that moves the cursor and then produces
nothing therefore leaves the new position to a matcher set chosen for the
old one. The canonical matcher relies on this: it emits a flow
collection's opener itself after an anchor or a tag precisely because the
fixed-token matcher will not get a clean look at the advanced position.

The two chains are not built the same way, so two compensations are
needed here, and both are deliberate:

- `lex::claimable_after_move` refuses a character the canonical chain
  would have left unclaimed.
- `text::number_run` stands in for the number matcher, which the
  canonical chain still reaches after a move and this one does not (the
  engine gates that matcher on a character captured before the custom
  matchers ran). Without it `a: &an 1\n%YAML 1.2` folds the directive
  line into the scalar.

The original 4,348-case adversarial comparison found one value difference
and thirteen places where all runtimes refused at different positions.
Parser 0.12.9 closed the recorded position class; its two representatives
now report the canonical 5:1 and remain parity assertions. The one value
difference was a one-character predicate in the typed tag's value scan,
since repaired: the input is a row of `../test/spec/directives.tsv`, and
`a_tag_before_a_directive_line_resolves_the_canonical_way` in
`tests/divergence_test.rs` keeps the reason beside it.

## Scanning is by byte, columns count characters

Every character YAML gives syntactic meaning is ASCII, and UTF-8 never
puts an ASCII byte inside a multi-byte sequence, so a byte comparison is
a character comparison and a byte offset that stopped at one is a
character boundary. That is how the Go port scans and how this one does.

Columns are the exception: they count CHARACTERS, so `advance_cols`
converts the consumed span with `chars().count()`. Conflating the two is
the defect `go/column_units_test.go` was written for, and a slice taken
at a byte offset that is not a boundary panics, which is what
`is_doc_marker` and `is_struct_tag` compare byte by byte to avoid.

## Two matchers, not a check hook

The canonical plugin puts block scalars and plain scalars in
`options.text.check`. This engine's check hook sees the lexer alone, and
a YAML plain scalar needs the per-parse flow-depth cache, so the same
work is registered as a SECOND custom matcher, `@yaml-text`, at order
`7.5e6`. That band runs after the number matcher and before the text
matcher, which is exactly where `text.check` runs. The main matcher,
`@yaml-matcher`, is at `5e5`, below the first built-in band.

The canonical `number.check` hook and its `skipNumberMatch` flag have no
counterpart: where the canonical matcher sets the flag and returns
nothing, this one calls the plain-scalar handler directly, which reaches
the same token and cannot leave a flag set for the next parse.

## The node cell

A pushed or replaced rule SHARES its parent's `Rc<RefCell<Value>>`, so
`*rule.node.borrow_mut() = v` overwrites the parent's node too. An
assignment, `r.node = v` in TypeScript, installs a fresh cell here
(`set_node`). `yamlBlockList` and the `indent` path through `list` both
assign, because the canonical port assigns a fresh array there and passes
it along in `k`; every rotation of those rules then shares the fresh cell,
which is what makes the elements land in one list without `k` carrying
the array at all.

The one deliberate write THROUGH a shared cell is `finalize_stream`:
a rotation through `r: stream` shares the start rule's cell, which is the
parse root, so writing through it is the Rust spelling of the canonical
`ctx.root().node = result`.

## `undefined` in a mapping

`yamlElemPair` assigns `rule.node[key] = rule.child.node` in the canonical
port, and a `child.node` of `undefined` there makes the key present but
drops it from every serialization. This engine turns `Undefined` into
null on the way out, so the entry is left out instead (`store_elem_pair`)
and the serialized map agrees. `- i: ` at end of source is the shape.

## The grammar is generated

`src/lib.rs` carries a copy of `../yaml-grammar.jsonic` between
`// --- BEGIN EMBEDDED …` markers, written by `../ts/embed-grammar.js`,
which now has a Rust target guarded on `rs/src/lib.rs` existing. Edit the
`.jsonic` and run `npm run embed` in `ts/`; never hand-edit between the
markers. `tests/grammar_test.rs` compares all three embedded copies
against the file.

The text is parsed at install time with `tabnas_jsonic::parse`, exactly
as the TypeScript and Go ports parse their copies, and then converted to
the engine's grammar document. jsonic's numbers are doubles, so
`integral_numbers` puts whole ones back into integer form before the
alternate decoder reads `b: 2` as a backtrack count.

## The docs are gated, and this crate's page is in the set

`README.md` is a published page, written to the published-set rules: no
em dash, no first person, no links to any `AGENTS.md`, no project
history. It is listed in `ts/scripts/gated-docs.cjs`, so Vale, the
`docs-style` suite in `ts/test/docs.test.js` and the docs workflow all
read it. Four terms it needed are accepted by name in
`.vale/styles/config/vocabularies/Tabnas/accept.txt`, and the alert
counts `.vale.ini` and `docs/STYLE-GUIDE.md` record were re-measured
when the page joined the set. Editing the page moves those counts, so
re-measure with `node ts/scripts/vale-counts.cjs --write` (or
`make prose-counts`) and run `make prose` before calling it done.

This file is internal, is not in that set, and may be blunt.

## The README is doctested

`src/lib.rs` includes `README.md` as rustdoc under `#[cfg(doctest)]`, so
every `rust` fence in it runs on `cargo test --doc` (they show up as
`readme_examples (line N)`). rustdoc runs each fence as written, so a
fence must be a complete program: wrap it in
`fn main() -> Result<(), Box<dyn std::error::Error>> { ... Ok(()) }`
rather than using `?` at the top level, and never use hidden `# ` lines,
which render as garbage on GitHub. The `toml` and `bash` fences are not
run.

## How this port was checked

Beyond the shared fixtures and the conformance suite, the port was
compared against the canonical TypeScript by running both over one corpus
and diffing.

| corpus | inputs | differing when measured |
|---|---|---|
| fixture rows, suite inputs and every string literal in the Go tests | 822 | 1, the astral column |
| generated documents of realistic YAML shape | 8,408 | 0 |
| generated adversarial token soup | 4,348 | 14 |

Of the fourteen originally measured, one is a value and thirteen were the
place a refusal all three runtimes make was reported. Parser 0.12.9 closed
the recorded position class; both representatives now agree at 5:1. The
value difference is repaired too, and `tests/divergence_test.rs` keeps
both as parity assertions. A change to the lexer or the grammar deserves
the same treatment before it is called done: build the canonical TypeScript
beside a copy of this crate, run both over a generated corpus, and diff.
