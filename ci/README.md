# ci/

The script the Rust gate runs, [`rust/run.sh`](rust/run.sh), and notes on
this repository's own CI workflows. `.github/workflows/rust.yml` calls
that script, and you can run it locally too.

The workflows themselves live in `.github/workflows/`. To change CI, edit
them there in a reviewed pull request: session credentials can push
workflow changes (admin `DECISIONS.md` ADR-8, as amended on 2026-09-24),
so staging a workflow here for a maintainer to promote is optional.

`ci.yml`, `crates-release.yml`, `release.yml`, `notify-status.yml`,
`scorecard.yml` and `deps-gate.yml` also have a template in admin
`rollout/workflows/yaml__<file>`. Mirror a change there in the same change:
admin `scripts/verify.sh` compares the two, and
`rollout/apply-workflows.sh --apply` pushes the template's text back.
`clib.yml` and `clib-release.yml` are stamped from admin
`tasks/clib-template/`, so change the template and restamp.

Sessions still cannot push tags. Releases therefore go through
`workflow_dispatch`, and a workflow that runs only on a tag push needs a
maintainer to push that tag.

## Promoted

Both of these were staged here and now run from `.github/workflows/`:

- **`rust.yml`**, the Rust gate: `rs/` built, tested,
  `rustfmt`-checked and clippy-clean at `-D warnings`. The commands live
  in `ci/rust/run.sh`, which the workflow calls and you can run too;
  `make test-rs` is the fast inner loop.

  It is standalone rather than an arm of `ci.yml`, because `ci.yml`
  calls the org-shared polyglot workflow, which takes no Rust input, so
  the Rust port is gated without changing `tabnas/.github`. Every crate
  comes from crates.io at the version `rs/Cargo.lock` records, and no
  other repository is cloned. Until 10 December 2026 the job cloned
  `parser`, `jsonic`, `json` and `support` beside the checkout, for a
  manifest that took them by path.

  Its `paths` lists name the grammar and its embedder as well as `rs/`,
  because `rs/src/lib.rs` carries a generated copy of
  `yaml-grammar.jsonic` and `rs/tests/grammar_test.rs` compares the two.

  Every cargo command runs `--locked`, so the gate tests the resolution
  the committed lock records, and a dependency moved without its lock
  fails. See the comment in `ci/rust/run.sh`.

- **`docs.yml`** — the prose gate: Vale over the reader-facing pages at
  the levels set in `.vale.ini`, on the file list
  `ts/scripts/gated-docs.cjs` produces. See `docs/STYLE-GUIDE.md`.

  It needs no sibling checkouts and no secrets, and pins its own Vale
  version. Errors fail the job; warnings go to the run summary as a
  report. `make prose` runs the identical check locally, and the test
  suite runs the other half of the gate (`ts/test/docs.test.js`).
