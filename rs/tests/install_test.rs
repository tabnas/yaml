// The install section of `README.md` takes every crate from crates.io,
// and the manifest it describes does the same.
//
// Every tabnas crate this one depends on is a crates.io requirement in
// `Cargo.toml` (admin ADR-34), so a reader who lists the crates the page
// names builds what this repository builds, and needs no checkout. Until
// 10 December 2026 the page also showed how to build the crates from
// sibling checkouts, and this file held that to the path dependency
// closure: the page had twice advertised a manifest that did not
// resolve, once without the `tabnas-jsonic` entry, once without the
// transitive `json` checkout. Both were read and not run, because the
// `toml` fence is not a doctest. The same reasoning holds the page now:
// the fence names each crate a consumer has to list, each by a crates.io
// version that admits the one this repository builds against, and the
// section names no checkout to clone. A dependency added to the manifest
// without its entry, or a release the page has fallen a minor version
// behind, fails here rather than on a reader's machine.

mod common;

use std::collections::BTreeMap;
use std::fs;
use std::path::{Component, Path, PathBuf};

use regex::Regex;

/// One dependency entry of a manifest: its key, the package it names
/// (`package = "..."` where it renames, else the key), and the `version`
/// and `path` it gives, if any.
#[derive(Debug)]
struct Entry {
    key: String,
    package: String,
    version: Option<String>,
    path: Option<String>,
}

/// The `name = "1.2"` and `name = { ... }` entries under every table
/// whose header ends in `dependencies` (`[dependencies]`,
/// `[dev-dependencies]`, `[build-dependencies]` and the
/// `[target.'...'.dependencies]` forms), keyed by table.
fn dependency_tables(text: &str) -> BTreeMap<String, Vec<Entry>> {
    let plain = Regex::new(r#"^([A-Za-z0-9_-]+)\s*=\s*"([^"]+)""#).unwrap();
    let inline = Regex::new(r#"^([A-Za-z0-9_-]+)\s*=\s*\{([^}]*)\}"#).unwrap();
    let field = |body: &str, name: &str| {
        Regex::new(&format!(r#"\b{name}\s*=\s*"([^"]+)""#))
            .unwrap()
            .captures(body)
            .map(|captures| captures[1].to_string())
    };
    let mut tables: BTreeMap<String, Vec<Entry>> = BTreeMap::new();
    let mut table: Option<String> = None;
    for line in text.lines() {
        let line = line.trim();
        if line.starts_with('[') {
            let name = line.trim_matches(|c| c == '[' || c == ']').to_string();
            table = name.ends_with("dependencies").then_some(name);
            continue;
        }
        let Some(name) = &table else { continue };
        let entry = if let Some(captures) = plain.captures(line) {
            Entry {
                key: captures[1].to_string(),
                package: captures[1].to_string(),
                version: Some(captures[2].to_string()),
                path: None,
            }
        } else if let Some(captures) = inline.captures(line) {
            let body = &captures[2];
            Entry {
                key: captures[1].to_string(),
                package: field(body, "package").unwrap_or_else(|| captures[1].to_string()),
                version: field(body, "version"),
                path: field(body, "path"),
            }
        } else {
            continue;
        };
        tables.entry(name.clone()).or_default().push(entry);
    }
    tables
}

/// `[package]` `version` of a manifest.
fn package_version(text: &str) -> String {
    let mut in_package = false;
    for line in text.lines() {
        let line = line.trim();
        if line.starts_with('[') {
            in_package = line == "[package]";
            continue;
        }
        if in_package {
            if let Some(rest) = line.strip_prefix("version = ") {
                return rest.trim_matches('"').to_string();
            }
        }
    }
    panic!("the manifest has a [package] version");
}

/// Whether a caret requirement (`"0.7"`, `"0.7.12"`, cargo's default)
/// admits a version. Only the plain numeric form is read, which is the
/// only form the page and the manifest write.
fn caret_admits(requirement: &str, version: &str) -> bool {
    let numbers = |text: &str| -> Vec<u64> {
        text.split('.')
            .map(|part| {
                part.parse()
                    .unwrap_or_else(|_| panic!("`{text}` is not a plain version"))
            })
            .collect()
    };
    let want = numbers(requirement);
    let have = numbers(version);
    assert_eq!(have.len(), 3, "`{version}` is not MAJOR.MINOR.PATCH");
    // The leftmost non-zero part of the requirement may not move; the
    // parts after it may only rise.
    let fixed = want
        .iter()
        .position(|&part| part != 0)
        .unwrap_or(want.len() - 1);
    for (at, &part) in want.iter().enumerate() {
        if at <= fixed {
            if have[at] != part {
                return false;
            }
        } else {
            return have[at..] >= want[at..];
        }
    }
    true
}

/// `path` resolved against a directory, without touching the disk, so a
/// path that names nothing is still judged by where it points.
fn lexical_join(base: &Path, path: &str) -> PathBuf {
    let mut out = PathBuf::new();
    for component in base.join(path).components() {
        match component {
            Component::ParentDir => {
                out.pop();
            }
            Component::CurDir => {}
            other => out.push(other.as_os_str()),
        }
    }
    out
}

/// The repositories the section names, as a SET of names rather than a
/// set of substrings. A substring search cannot answer this question:
/// `https://github.com/tabnas/jsonic` contains
/// `https://github.com/tabnas/json`.
fn named_repositories(install: &str) -> Vec<String> {
    let url = Regex::new(r"https://github\.com/tabnas/([A-Za-z0-9._-]+)").unwrap();
    url.captures_iter(install)
        .map(|captures| captures[1].to_string())
        .collect()
}

fn install_section(readme: &str) -> &str {
    let start = readme
        .find("\n## Install")
        .expect("README.md has an Install section");
    let rest = &readme[start + 1..];
    let end = rest[3..].find("\n## ").map_or(rest.len(), |at| at + 3);
    &rest[..end]
}

fn toml_fence(install: &str) -> &str {
    let start = install.find("```toml").expect("a toml fence in Install");
    let end = install[start + 7..]
        .find("```")
        .map(|at| start + 7 + at)
        .expect("the fence closes");
    &install[start + 7..end]
}

#[test]
fn the_install_section_takes_every_crate_from_crates_io() {
    let crate_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let manifest = fs::read_to_string(crate_dir.join("Cargo.toml")).expect("Cargo.toml");
    let readme = fs::read_to_string(crate_dir.join("README.md")).expect("README.md");
    let install = install_section(&readme);

    let named = named_repositories(install);
    assert!(
        named.is_empty(),
        "rs/README.md's Install section names {named:?}, as though a reader had a \
         repository to clone; every crate comes from crates.io, so none does"
    );

    let fence = dependency_tables(toml_fence(install));
    let listed = fence
        .get("dependencies")
        .expect("the toml fence has a [dependencies] table");
    for entry in listed {
        assert!(
            entry.path.is_none() && entry.version.is_some(),
            "the toml fence in rs/README.md gives `{}` no crates.io version: {entry:?}",
            entry.key
        );
    }

    // The crates a consumer's manifest has to list: this one, and every
    // tabnas crate it depends on directly, which the page's examples
    // reach into (a dependency's dependencies are not passed on to its
    // dependents). Each is held to the version this repository builds
    // against, so the page cannot fall a minor release behind.
    let tables = dependency_tables(&manifest);
    let mut owed: Vec<(String, String)> = tables
        .get("dependencies")
        .expect("Cargo.toml has [dependencies]")
        .iter()
        .filter(|entry| entry.package.starts_with("tabnas"))
        .map(|entry| {
            let version = entry
                .version
                .clone()
                .unwrap_or_else(|| panic!("Cargo.toml gives `{}` no crates.io version", entry.key));
            (entry.package.clone(), version)
        })
        .collect();
    assert!(
        owed.iter().any(|(package, _)| package == "tabnas-jsonic"),
        "the manifest no longer names tabnas-jsonic; this test's premise has moved: {owed:?}"
    );
    owed.push(("tabnas-yaml".to_string(), package_version(&manifest)));
    for (package, version) in &owed {
        let entry = listed
            .iter()
            .find(|entry| &entry.package == package)
            .unwrap_or_else(|| panic!("the toml fence in rs/README.md has no `{package}` entry"));
        let requirement = entry.version.as_deref().expect("checked above");
        assert!(
            caret_admits(requirement, version),
            "the toml fence in rs/README.md asks for `{package} = \"{requirement}\"`, which \
             does not admit {version}, the version this repository builds against"
        );
    }
}

#[test]
fn the_manifest_takes_no_dependency_from_outside_the_repository() {
    let crate_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let manifest = fs::read_to_string(crate_dir.join("Cargo.toml")).expect("Cargo.toml");
    let root = lexical_join(&common::repo_root(), ".");
    let tables = dependency_tables(&manifest);
    assert!(
        tables.get("dev-dependencies").is_some_and(|entries| entries
            .iter()
            .any(|entry| entry.package == "tabnas-support")),
        "the test suite's fixture runner is a dev-dependency to check: {tables:?}"
    );
    for (table, entries) in &tables {
        for entry in entries {
            if let Some(path) = &entry.path {
                let target = lexical_join(crate_dir, path);
                assert!(
                    target.starts_with(&root),
                    "[{table}] {} takes `{path}`, outside this repository; a committed \
                     manifest names a published version (admin ADR-34)",
                    entry.key
                );
            } else if entry.package.starts_with("tabnas") {
                assert!(
                    entry.version.is_some(),
                    "[{table}] {} names no crates.io version: {entry:?}",
                    entry.key
                );
            }
        }
    }
}

#[test]
fn caret_admits_reads_cargos_default_requirement() {
    assert!(caret_admits("0.7", "0.7.12"));
    assert!(caret_admits("0.7.12", "0.7.12"));
    assert!(caret_admits("0.7.3", "0.7.12"));
    assert!(!caret_admits("0.7.13", "0.7.12"));
    assert!(!caret_admits("0.6", "0.7.12"));
    assert!(!caret_admits("0.8", "0.7.12"));
    assert!(caret_admits("1.2", "1.9.0"));
    assert!(!caret_admits("1.2", "2.0.0"));
    assert!(!caret_admits("1.2.5", "1.2.4"));
    assert!(caret_admits("0.0.3", "0.0.3"));
    assert!(!caret_admits("0.0.3", "0.0.4"));
}
