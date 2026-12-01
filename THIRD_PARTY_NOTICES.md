# Third-party notices

kiro2anthropic is MIT licensed (see [LICENSE](./LICENSE)). It vendors no
third-party source code. This file records where the protocol implementation was
learned from, and what the module depends on at build time.

## Protocol references (read-only, not vendored)

The Anthropic ↔ Kiro conversion in `internal/kiro/` and the credential handling in
`internal/auth/` were written by studying these projects. Their sources are
cloned into `refs/` for comparison during development only: `refs/` is
gitignored, is not built, is not linted, and ships in no release archive. No code
was copied verbatim; the implementation is original and follows this repository's
own structure and tests.

| Project | Language | Licence (verified 2026-12-01) | What was studied |
|---|---|---|---|
| [Quorinex/Kiro-Go](https://github.com/Quorinex/Kiro-Go) | Go | MIT | AWS EventStream frame handling, `generateAssistantResponse` endpoint and header shape, account model |
| [ZyphrZero/kiro.rs](https://github.com/ZyphrZero/kiro.rs) | Rust | MIT | Protocol detail that `codex2api`'s Kiro layer ports; consulted for the same facts |
| [james-6-23/codex2api](https://github.com/james-6-23/codex2api) | Go | **no licence file — all rights reserved** | Anthropic Messages → Kiro request conversion shape, model ID normalisation, effort gating |

The last row deserves a warning: that repository publishes no `LICENSE` file, so
its code carries no grant of rights. Nothing from it was copied here — the
implementation in `internal/kiro/` is original and independently tested — but if
you want to reuse *that* project's code, ask its author first. Facts about a wire
protocol (header names, endpoint paths, event type strings) are not themselves
copyrightable, which is why studying them to write independent code is fine.

No third-party source is redistributed here, so none of these licences attach to
this repository's files. Copying code out of any of those projects into your own
fork is your responsibility to license correctly.

## Build-time dependencies

`go.mod` lists them; all are permissively licensed. The two that matter for
packaging:

| Module | Licence | Role |
|---|---|---|
| `github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream` | Apache-2.0 | Decodes AWS EventStream frames |
| `modernc.org/sqlite` | BSD-3-Clause | Pure-Go SQLite driver, used read-mostly against `kiro-cli`'s `data.sqlite3` |

`modernc.org/sqlite` being pure Go is what lets every release target build with
`CGO_ENABLED=0` into a single static binary.

## Trademarks

`Kiro` is a product of Amazon Web Services. `Anthropic`, `Claude`, and
`Claude Code` belong to Anthropic. This project is unofficial, is not affiliated
with either company, and claims no rights in those names.
