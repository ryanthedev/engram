# Reconciler: let a paraphrased key supersede (domod #127, second half)

**Date:** 2026-11-08 · **Branch:** `feat/key-resolver` (from `main`) · **Status:** built and measured; normalization on, judge off by default · **Follows:** `2026-11-08-reconciler-cardinality.md`

## Problem

`RuleReconciler` supersedes only on an exact subject + predicate match. A later fact that states the same attribute under a paraphrased key ("located at" vs `located_at`, "Engram" vs `engram`, `agent_dispatch_approval_preference` vs `agent_dispatch_approval_policy`) is ADDed beside the old one, so both stay current and the old value is never retired. The 2026-10-25 research measured it: of ~3,000 facts, 2,188 distinct predicates, and a better prompt didn't move cross-event shared keys (1 vs 1), because the extractor never sees the keys already stored.

Read-only snapshot of the live store (6,212 facts, 2026-11-08), replayed in creation order:

| | Facts |
|---|---|
| Already share an exact key with a live fact (rule 4 works today) | 100 |
| Share a key only after case/punctuation/spacing normalization | 12 |
| Same subject, a different predicate, from another event (a judge would be asked) | ~1,189, ~4 candidates each |

Similar wording alone is a poor signal: `repository_path` vs `repository`, `runs_as` vs `runs_on` and `custom_domain` vs `custom_domain_routing_status` overlap heavily but are different attributes.

## Design: resolve the key, then let rule 4 decide

A **key resolver** runs before `RuleReconciler`. It may *rekey* the incoming fact to a live candidate's exact subject and predicate. The existing rules then do the rest: same key and different object means UPDATE (or late-arrival insertion if the fact is older); identical object means NOOP.

Rekeying, rather than a cross-key UPDATE, keeps every key-based invariant intact: valid-time neighbors, sweep rule (d), chain grouping and `closeSupersededEdge` all assume a chain lives under one subject + predicate. A cross-key supersede of a newer predecessor would reach late-arrival insertion, find no successor under the fact's own key, and fail into retries.

The resolver acts only when no live candidate already has the fact's exact key (so in-batch determinism, DW-2.7, is untouched). Then, in order:

1. **Normalization (deterministic, always on).** Canonical form: lowercase, with runs of whitespace, `_` and `-` folded to `_`; every other character kept, and a key that folds to nothing never matches (a security review caught that ASCII-only tokens made different non-ASCII keys, and "C++" and "C", collide). If a live candidate's canonical subject and predicate equal the fact's, adopt the candidate's spelling. Ties go to the latest head by (valid_at, content_key, id).
2. **Resume pre-check (deterministic).** A live candidate from the same event and extractor version with the identical statement and object, under another key, means an earlier attempt already rekeyed this fact: adopt that key, so a crash-and-resume can't write a second copy.
3. **Judge (optional, off by default).** Asks a model whether the fact states the **same attribute of the same subject** as any of up to 6 candidates. Not "does it replace": replacement and its time order are rule 4's job. The prompt says "when unsure, answer none".

The judge is asked only when:

- the fact is single-valued (`cardinality` not `many`);
- a candidate has the same canonical subject but a different canonical predicate, isn't from the same event, and isn't `many`.

Candidates are capped at 6, ranked by statement token overlap.

The judge is fail-safe: any transport, timeout or parse failure keeps the extracted key, the same pattern as the graph tier's `HTTPJudge`.

**Resume:** the ledger now records each fact's completed action under the doc ID of its *extracted* key, so a resumed event skips facts already written, whatever key they landed under. For facts that weren't rekeyed the ID is the same as before, so existing ledgers keep working.

## Wiring

- `ingest.KeyResolver` and `ingest.Rekeyer{Judge}`; `ingest.HTTPKeyJudge` (OpenAI-compatible, JSON schema in `response_format`).
- Worker: resolve after stamping, recompute content key and doc ID, then reconcile.
- engramd flags `-reconcile-judge-url` and `-reconcile-judge-model`. Empty means normalization only.
- Extract shim: honor a request's `response_format.json_schema.schema` instead of always forcing the facts schema, so any judge can run through the CLI backends on the local stack. The facts schema stays the default. The ensemble backend routes a custom schema to its judge model.

## Risk

This is the mirror image of the cardinality fix: a wrong rekey retires a true fact, the damage the sibling repair exists to undo. Precision matters more than recall. The judge stays off until its measured precision is acceptable to you, and normalization only merges keys that differ in case, punctuation or spacing.

## Tests

- **Resolver:** an exact key present leaves the fact untouched; case/punctuation/space variants adopt the existing spelling; a same-event candidate is never sent to the judge; `many` on either side means no judge; judge "none" or failure leaves the fact untouched; a judge pick gives the fact the candidate's exact strings and a new content key; the resume pre-check adopts the earlier key.
- **Judge client:** parses a pick, "none", out-of-range and garbage (the last two mean none); sends the schema in `response_format`.
- **Worker:** a rekeyed fact lands as an UPDATE under the candidate's key with a recomputed doc ID; an older rekeyed fact goes through late arrival inside the key; DW-2.7 and outcome-parity tests pass with the resolver installed; a resume after a rekey doesn't write twice.
- **Shim:** `response_format` honored per backend; facts schema still the default.

## Measurement

Replay the snapshot in creation order, applying each decision so superseded facts leave the live pool:

- Normalization alone: the extra UPDATEs.
- With the judge, through a throwaway shim on :8099 using the real `HTTPKeyJudge`: calls made, rekeys proposed, and **hand-reviewed precision** on the proposed rekeys (all of them if there are 100 or fewer, otherwise a random 50).

Nothing writes to the live store.

## Results (2026-11-08)

Replay of the read-only snapshot (6,212 facts) through the real `Rekeyer` and `RuleReconciler`, in creation order, with each decision applied to the live pool. Candidates approximate `store.Candidates` (same canonical subject, top 10 by statement overlap).

| Mode | Updates | Duplicates merged (NOOP) | Rekeys |
|---|---|---|---|
| Exact match (today's rule, with the sibling guard) | 50 | 0 | 0 |
| Plus normalization (on by default) | 57 | 3 | 10 |
| Plus judge (Claude Sonnet via the ensemble shim) | 147 | 6 | 99 judged + 9 normalized |

**Normalization:** all 10 rekeys join the same key spelled differently (`deploys_via` / "deploys via", "World Master 2026" / `world_master_2026`). Whether the supersede that follows is right depends on the predicate being single-valued, exactly as for an exact match.

**Judge, hand-reviewed (all 99 final judged rekeys):** 75 correct, 10 wrong, 14 borderline, so precision is **76–90%**. Wrong examples: `non_residual_bit_cost` merged into `tail_bit_allocation`, `pkill_prompt_handling` into `process_termination_policy`, a photo benchmark protocol into a video test methodology, `default_kitty_graphics` into `supports`. Each would retire a true fact. The annotated review is `.code-foundations/repairs/2026-11-08-key-judge-review.txt` (first-pass matches; untracked).

**Cost:** the judge was asked about 1,190 questions across 6,212 facts, about one call per five facts, at ~5–8 s each (Sonnet through the CLI shim). Answering all of them took ~9 minutes with 8 in parallel.

**Recommendation:** leave the judge off. At roughly one wrong merge in ten it would retire ~10 true facts per ~6,000 to fix ~90 stale ones. Before enabling it, tighten the gate (e.g. require the two predicates to share a word, or ask for the judge's confidence and act only on high) and re-measure against the cached answers.

## Gate (2026-11-08, follow-up)

`Rekeyer.MinPredicateOverlap` (engramd `-reconcile-judge-min-overlap`, default 0.25; only applies with the judge on, and the judge stays off by default). The judge is asked only if some option's predicate shares at least that fraction of content words with the fact's (Jaccard; stop words and a plural "s" dropped), and a pick below the bar is ignored. The options sent are unchanged, so cached answers stay valid.

Re-measured from cached answers only (no new Sonnet calls; 14 questions the gate newly raised were counted as "none", so the gated numbers are a slight lower bound):

| | Updates | Judged rekeys | Judge calls | Correct / borderline / wrong |
|---|---|---|---|---|
| Judge, no gate | 147 | 99 | 1,180 | 75 / 14 / 10 (76–90%) |
| Judge, overlap ≥ 0.25 | 101 | 46 | 171 | 41 / 5 / 0 (89–100%) |

Caveat: the 0.25 threshold was chosen on these same 99 labeled rekeys, so 0 wrong is optimistic. Before enabling, measure on facts written after 2026-11-08.
