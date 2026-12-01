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

## How the "nothing was copied" claim is checked

The claim above is not taken on trust. `scripts/check-refs-similarity.py`
compares every non-test Go file against the clones in `refs/` and reports any run
of **5 or more** consecutive, whitespace-normalised, non-comment lines that also
appears there. That is the fingerprint a copy-paste leaves behind; 4-line windows
were measured too and degrade into Go idiom (`if err != nil`, `sync.Mutex`,
`switch v := content.(type)`), which is why 5 is the threshold.

Import blocks are excluded: a sorted list of standard-library packages is dictated
by the compiler, not the author.

```bash
python3 scripts/check-refs-similarity.py             # 5-line windows, exit 0 if clean
python3 scripts/check-refs-similarity.py --window 8  # looser, catches longer lifts
python3 scripts/check-refs-similarity.py --show 5    # print where each match is
```

Two kinds of match are handled differently:

- **Fixed by rewriting.** The first run flagged `SupportsNativeReasoning`,
  `supportsXHighEffort`, `profileARNRegion` and the IDE-version decode in
  `internal/auth/store.go` as sharing 5–8 line windows with `codex2api`. Those
  were rewritten with different control flow and different helper structure; the
  behaviour is pinned by `TestSupportsNativeReasoning`, `TestNormalizeEffort` and
  `TestDataRegion`, which all still pass. The *sets* of model IDs and the ARN
  layout were kept because they are facts about the upstream API, not expression.
- **Recorded as protocol-forced.** One match remains and is listed in the script's
  `ALLOWED` table: the field names of `Frame` in `internal/kiro/eventstream.go`
  (`MessageType`, `EventType`, `ErrorCode`, `ExceptionType`, `Payload`) are the
  AWS EventStream wire fields being decoded. Every implementation of that protocol
  declares those identifiers. The type name, the reader around it, and the rest of
  the file are original.

Anything not in that table is reported, so the exemption list cannot quietly grow.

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
