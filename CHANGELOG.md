# Changelog

Notable changes to DraftProof. Versions follow SemVer; each release ships
goreleaser binaries for Linux, macOS and Windows on the GitHub releases page.

## v0.4.0 — 2026-12-26

### Fixed

- `watch` ignores Word/WPS `~$` lock files and `.tmp`/`.swp` temporaries by
  matching the basename of each event path, so a lock file no longer enters the
  store as a second document that made single-document `export` fail.
- `watch` resolves a symlinked watch root with `filepath.EvalSymlinks` and
  fails when no directory would actually be watched, instead of running
  silently with zero captures.
- `watch` takes an exclusive OS lock on `.draftproof/watch.lock`; a second
  watcher on the same directory fails with a clear already-running error
  instead of forking the hash chain.
- `watch` returns every non-ENOENT read error during capture and reports it on
  stderr instead of silently dropping the save.
- A failed final-flush capture at shutdown now returns an error and a non-zero
  exit status, with every pending save still attempted.
- `verify` recomputes the session breakdown from the snapshots and rejects
  receipts whose `sessions` disagree with it, and requires every snapshot's
  signed doc id and path to match the receipt's document block.
- `export` allocates collision-proof receipt names (timestamp plus a short
  document id) and writes the `.dpb` and `.html` pair create-exclusively, so
  two exports in the same second never overwrite an earlier receipt.

### Changed

- Version surfaces unified at 0.4.0; exported receipt names gain a short
  document id (`receipt-<timestamp>-<doc-id>.dpb/.html`). Existing commands and
  the receipt format remain compatible with v0.3.0.

## v0.3.0 — 2026-11-22

### Fixed

- `verify` now re-derives the receipt's document block (snapshot count, first and
  last save time, doc id, path) from the enclosed snapshots and fails when they
  disagree; a receipt with no snapshots is rejected instead of printing PASS.
- `export` validates the hash chain — seq contiguity, prev_hash links and the
  genesis record — before signing, and refuses to write a receipt that `verify`
  is bound to reject, naming every breakpoint it found.
- `export --since` with a moment at or before the first save is a full-chain
  export: a complete chain is no longer labelled a sub-chain (which had disabled
  the genesis assertion in `verify`).
- `--since` receipts no longer count the window's first snapshot's existing
  bytes as "bytes added"; the printable HTML marks that first row as a baseline
  instead of a size delta. Receipts exported by v0.2.0 keep verifying, because
  the verifier accepts both the old and the corrected accounting rule.

### Changed

- Sub-chain receipt stats report the growth inside the selected window.

## v0.2.0 — 2026-10-18

### Fixed

- `watch` flushes the last save still inside its debounce window on
  Ctrl-C/SIGTERM instead of dropping it, and timer callbacks can no longer race
  shutdown.
- `init` refuses to overwrite an unreadable or corrupt `author.key`, protecting
  the key-card fingerprint that was pre-registered with an advisor.

### Changed

- Version surfaces unified at 0.2.0; bilingual product site and Pages workflow.

## v0.1.0 — 2026-09-13

- First release: `init` (ed25519 key pair + printable key card), `watch` (signed
  snapshot hash chain), `log` (writing timeline), `export` (`.dpb` receipt +
  printable HTML) and `verify` (offline re-check with breakpoint localization).
