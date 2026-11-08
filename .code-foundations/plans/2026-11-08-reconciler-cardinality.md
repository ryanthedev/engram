# Reconciler: stop retiring true sibling facts

**Date:** 2026-11-08 · **Branch:** `fix/reconciler-cardinality` · **Tracks:** domod #127 (supersession research)

## Problem

`RuleReconciler` rule 4 supersedes any live fact with the same subject + predicate. For a predicate that legitimately holds many values, each new value retires the last, so only the newest stays current.

Measured on the live store (OpenSearch :9201, 2026-11-08), 90 facts supersede another:

| Kind | Count | What they are |
|---|---|---|
| Same source event, same extractor version, same valid time | 50 | Almost all sibling values from one event: 7 git trailers in a chain, `has_tier: pro / free`, `has_cut_mock_section: Active sessions / Email notification prefs`, `contains entry: …` lists. A few are paraphrased duplicates. |
| Same source event, newer extractor version | 14 | Re-extractions: superseding the older version is correct. |
| Different source events | 26 | Almost all real updates: `version 0.11.0 → 0.12.0`, statuses, corrected results. |

One event can't correct a value it asserts for the same moment (the extraction prompt already says to emit only the corrected fact), so a same-event, same-version, same-valid-time supersession is always a sibling or a duplicate, never an update. One event *can* narrate history (owner ana from March 2, bob from March 3); those facts differ in valid time and must still supersede (DW-2.7).

## Design

Two layers in `RuleReconciler`, both pure functions of the fact and its candidates.

1. **Sibling guard (rule 4a).** A live same-key head that shares a source event with the incoming fact, has the same `extractor_version` *and* the same `valid_at` is a sibling: it's skipped when choosing the head, so the fact is ADDed (or updates an older non-sibling head). Re-extraction under a bumped version and history narrated in one event still supersede.
2. **Declared cardinality.** The extraction wire shape gains an optional `"cardinality": "one" | "many"` field (absent means `one`, so existing extractors and fixtures behave as before). An incoming `many` fact never supersedes on a key match: it's ADDed. Rule 2 (same content key means NOOP) still dedups exact repeats. Only the incoming fact's declaration decides; a stored head can't veto it.

Rule 3 (empty object means retraction) is unchanged.

**Edge case, decided:** a key with two or more live values (siblings) that receives an incoming `one` fact from another event: the incoming declaration wins and supersedes the newest value, as today. Treating "two or more live values" as evidence of `many` would freeze a single-valued key such as `status` forever after one sibling slip.

## Storage

`cardinality` is stored on the fact (keyword, written only when `many`). The ledger caches extractions as the same JSON, so it must be a real field. The semantic index is `dynamic: strict`, so:

- `templates/semantic.json` gains `cardinality: keyword`.
- `store.Apply` gains an additive mapping sync: for each existing tier index, it PUTs the template's properties that the live mapping lacks. It never changes an existing field.

**Deploy:** engramd runs `store.Apply` at boot, so restarting engramd on the new build adds the field before its worker writes. Rebuild and restart the extract shim for the new schema. Either order is safe: an old engramd ignores the unknown `cardinality` field (plain `json.Unmarshal`), so a new shim against it only loses the signal until engramd restarts. How the compose `local-engramd-1` container picks up a new build (image rebuild or bind mount) wasn't checked.

## Timeline rules that assumed one value per key

Two places treated every fact under a subject + predicate as one timeline, which `many` values break. Both now ignore `many` values:

- **Sweep rule (d)** trimmed a closed record to the next record's valid time. With a `many` value in between, it rewrote true history. `many` values now neither bound nor get trimmed.
- **Late arrival** trimmed the closed predecessor containing a historical fact. It no longer trims a `many` value; a single-valued overlap hidden behind one is left to rule (d).

## Prompt and shim

- The predicate bullet stops saying "exactly ONE value … put the whole list in one object". Single-valued attribute predicates stay preferred. A genuinely multi-valued relation emits one fact per value, each with `"cardinality":"many"`.
- `cmd/engram-extract-shim`: `factsSchema` and the `fact` struct gain `cardinality` (the schema uses `additionalProperties:false`, so the field must be listed). The ensemble merge must carry it through.
- `RuleExtractor` gains a `many:` directive (`many: s | p | o [@ t]`) so tests can exercise it end to end.

## Tests (the gate)

- `reconciler_test.go`: same event + same version → ADD; same event + different version → UPDATE; cross event → UPDATE; `many` → ADD; `many` + same content key → NOOP; retraction unchanged; two live values + incoming `one` → UPDATE of the newest.
- `extraction_test.go`: field absent → one; `many` → many; unknown value → `ErrMalformed`.
- `rule_test.go`: `many:` directive.
- `store`: the mapping sync adds a missing field and leaves existing ones alone (integration, against the dev cluster).
- Shim: the schema lists `cardinality`; parse carries it through.
- Sweep rule (d) and late arrival leave `many` values untouched.
- **Replay:** run all 90 live supersessions through the new `Reconcile` with the stored facts as candidates. Expected: 50 ADD, 40 UPDATE.

## Results (2026-11-08)

- Unit suite passes. Integration suites (dev cluster :9200) pass, except `TestDW_6_5_Integration_ExpansionLatencyP95`, which fails on `main` too (p95 ≈ 1.8–2.2 s against a 250 ms budget).
- The mapping sync added `cardinality` to the dev cluster's existing semantic index.
- Replay: 50 ADD, 40 UPDATE. The kept values read as true siblings; one looks like a single-valued key stated twice (`Atelier · concept_status`).
- Live shim smokes: Claude judge passes; agy passed 3 of 4 runs (the failure carried no schema error). The first schema, with `null` in the enum, was rejected by Gemini, so the field is a required `"one" | "many"` string. Codex is untested.
- Real prompt through agy: "cut these mock sections: A, B and C" came back as three `many` facts; "now at version 0.12.0" came back single-valued.

## Out of scope

- Repairing the 64 facts already retired. A follow-up can reopen them; the Herdr mod's Health tab ("Longest supersede chains") finds them.
- Paraphrased duplicates from one event now both stay live instead of one superseding the other. That's a small dedup regression in exchange for not losing true facts.
- Per-value retraction of a `many` key: an empty object still retracts only the newest value.
- Late-arrival successor selection still counts a `many` value as the bound: a late single-valued fact at t1, under a head at t3, with a `many` value at t2, lands closed at t2 instead of t3. Rule (d) only trims, so it stays short. Rare: it needs a late arrival onto a key that mixes single and `many` values.
