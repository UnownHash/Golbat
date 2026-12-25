---
name: golbat-review
description: Review Golbat code changes (a local branch, a diff, or a GitHub PR) against Golbat's own invariants — entity locking, decode-path workers, cache eviction races, Pokemon record layout, write-behind persistence, fort ids, proto wire quirks, filter semantics, webhooks. Use whenever reviewing, self-reviewing before a push, or responding to review of Golbat code; use alongside /code-review rather than instead of it.
---

# Golbat review

Golbat is a high-throughput ingest service: ~96 decode goroutines, millions of
resident entities, write-behind persistence and lock-free scan paths. Most
serious Golbat bugs were not generic Go mistakes — they broke a *project*
invariant (a blocking send that froze every decoder, an eviction callback
racing a re-add, an id census that checked values but not shapes). Linters
catch none of those. This skill is the checklist for them.

`CLAUDE.md` is the source of truth for architecture; this skill tells you
what to check. If the two disagree, CLAUDE.md wins and the skill needs a fix.

## Process

1. **Get the change.** Local work: `git diff origin/main...HEAD` (fetch
   first; compare against `origin/main`, not a stale local `main`). A PR:
   `gh pr diff <n>` and `gh pr view <n> --comments` — read existing review
   threads so you don't re-raise settled points.
2. **Read the PR/commit description** and note every claim it makes
   (perf numbers, "no behaviour change", "matches SQL semantics"). Claims are
   review targets — several past Golbat PRs carried confident claims that
   were wrong.
3. **Route by area.** List the touched files, map them with the table
   below, and read only the matching sections of
   [checklists.md](checklists.md). Always apply §1 (locking) and §13 (errors
   and logging) to anything under `decoder/`.
4. **Two passes, separately:**
   - *Correctness (blocking-first)* — races, lock discipline, data loss,
     wrong persisted/webhook output, crashes on untrusted input.
   - *Hot path and memory (evidence-first)* — allocations and lock holds on
     the decode/scan paths, struct growth. Ask for measurements; don't
     accept or reject perf changes on intuition.
5. **Verify before reporting.** For each candidate finding, trace the real
   call path or write a quick test/probe. Drop anything you can't
   substantiate, or report it explicitly as a question. Separate bugs the
   change *introduces* from ones that were *already there* — check against
   `origin/main` before blaming the diff.
6. **Report** (format below). Do not post to GitHub unless asked.

| Touched | Checklist sections |
|---|---|
| `decoder/<entity>.go` struct / setters | §4 record layout, §5 persistence, §9 webhooks |
| `decoder/pokemon.go` struct | §4 — **mandatory approval gate** |
| `*_state.go`, `get*Record*`, saves | §1 locking, §5 persistence, §9 webhooks |
| `*_decode.go`, `*_process.go`, `decode.go` | §6 numeric, §7 ids, §8 wire, §2 workers |
| `ottercache/`, `decoder/main.go` caches, eviction callbacks | §3 cache/eviction |
| `rtree_evictor.go`, `pokemonRtree.go`, `fortRtree.go` | §2 workers, §3 eviction, §10 scans |
| `stats.go`, `fort_tracker.go`, any `chan` | §2 workers |
| `api_*.go`, `huma_*`, `grpc/`, `*.proto`, `api.md` | §10 API and filters |
| `geo/` | §11 geo |
| `writebehind/`, `writebehind_batch.go`, `sql/`, `db/` | §5 persistence, §13 errors |
| `webhooks/` | §9 webhooks |
| `fortid*.go`, any id parsing | §7 ids |
| reloadable shared state (masterfile, geofences, config) | §12 reloads |
| anything claiming a perf win | §14 performance |
| `main.go` HTTP/gRPC servers, `raw_limiter.go` | §2 workers (ingest bounds), §10 API |
| tests / CI, `.golangci.yml`, `.github/workflows/` | §15 verification |
| mechanical cleanups (lint fixes, conversion removal, renames) | §15 build variants; review autofix output as hand-written code |
| architecture changes | §16 docs |

## Severity

- 🔴 **BLOCKING** — definite bug: race, deadlock, lost/corrupted writes,
  wrong DB/webhook/API output, crash on untrusted input, broken invariant.
- 🟠 **SHOULD FIX** — latent bug (correct today, breaks under a plausible
  future change), missing test for a risky path, unproven perf claim.
- 🟡 **NIT** — clarity, naming, comments. Keep these few; skip anything
  `gofmt`/golangci-lint already enforces.
- ❓ **QUESTION** — you suspect a problem but could not prove it; say what
  evidence would settle it.

## Reporting

Each finding states:

1. **What** is wrong, at `file:line`, naming the invariant it breaks.
2. **When it fails** — the concrete input, interleaving or state that
   triggers it, and the observable result (frozen decoders, duplicate row,
   `null` → `[]` in a webhook, panic).
3. **Fix** — a specific code change or the test that would expose it.

Rank most severe first. Mark pre-existing issues as such. No praise, no
summaries of what the code does, no restating the diff. If nothing survives
verification, say so plainly.

**Pokemon record gate:** if `Pokemon`, `PokemonData` or `PokemonOldValues`
changed, the report must include the field diff and the resulting size /
allocator class (see §4), flagged for explicit maintainer approval, and the
PR description must carry a "Pokemon record changes" section.

## What the linters already cover

If the diff itself changes `.golangci.yml`, this section does not apply to
it: review the lint-driven rewrites as you would any code, and run
`golangci-lint config verify` and `golangci-lint run` at the version CI pins
(`.github/workflows/lint.yml`).

`.golangci.yml` runs errcheck, govet, staticcheck, unused, ineffassign,
bodyclose, rowserrcheck, sqlclosecheck, errorlint, durationcheck,
copyloopvar, makezero, wastedassign and unconvert. Don't spend review on
those classes. Several high-risk classes were deliberately **not** enabled
because the linter could not tell intent from bug — these need human eyes:

- integer narrowing (`gosec` G115 — 200+ intentional conversions; see §6)
- `nil` vs empty slice before `json.Marshal` (`prealloc` would flip `null`
  to `[]`; see §5)
- partial enum switches (`exhaustive`; see §8)
- contexts in write-behind and startup paths (`contextcheck`/`noctx`)

Also: `golangci-lint --fix` is not trusted on condition logic — its
errorlint rewrite once turned "retry MySQL deadlocks" into "retry every
MySQL error". Review autofix diffs like hand-written code.
