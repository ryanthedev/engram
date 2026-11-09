package ingest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ryanthedev/engram/internal/ingest"
	"github.com/ryanthedev/engram/internal/memory"
)

// stubJudge answers with a fixed choice and records what it was asked.
type stubJudge struct {
	pick    int
	err     error
	calls   int
	options []memory.SemanticFact
}

func (j *stubJudge) SameAttribute(_ context.Context, _ memory.SemanticFact, options []memory.SemanticFact) (int, error) {
	j.calls++
	j.options = options
	return j.pick, j.err
}

func keyOf(f memory.SemanticFact) string { return f.Subject + "|" + f.Predicate }

// TestRekeyerNormalizesSpelling: a key that differs from a live one only in
// case, punctuation or spacing adopts the live spelling, with no judge.
func TestRekeyerNormalizesSpelling(t *testing.T) {
	j := &stubJudge{pick: -1}
	r := ingest.Rekeyer{Judge: j}
	in := from(fact("Engram", "default k", "10", t1), "e2", "v3")
	got, res := r.Resolve(context.Background(), in, []ingest.Candidate{live("c1", from(fact("engram", "default_k", "5", t0), "e1", "v3"))})
	if keyOf(got) != "engram|default_k" || res != ingest.ResolvedNormalized {
		t.Fatalf("got %s (%s), want engram|default_k normalized", keyOf(got), res)
	}
	if got.ContentKey != memory.ContentKey("t1", "engram", "default_k", "10") {
		t.Fatal("content key not recomputed for the new key")
	}
	if j.calls != 0 {
		t.Fatalf("judge called %d times, want 0", j.calls)
	}
	// The rekeyed fact now supersedes through rule 4.
	op, err := ingest.RuleReconciler{}.Reconcile(context.Background(), got, []ingest.Candidate{live("c1", from(fact("engram", "default_k", "5", t0), "e1", "v3"))})
	if err != nil || op.Kind != ingest.OpUpdate || op.PredecessorID != "c1" {
		t.Fatalf("after rekey: %v %v, want UPDATE c1", op, err)
	}
}

// TestRekeyerLeavesExactKeysAlone: when a live candidate already has the
// fact's exact key, the resolver never runs (DW-2.7 determinism).
func TestRekeyerLeavesExactKeysAlone(t *testing.T) {
	j := &stubJudge{pick: 0}
	in := from(fact("svc", "owner", "ana", t1), "e2", "v3")
	got, res := ingest.Rekeyer{Judge: j}.Resolve(context.Background(), in, []ingest.Candidate{
		live("c1", from(fact("svc", "owner", "bob", t0), "e1", "v3")),
		live("c2", from(fact("svc", "maintainer", "bob", t0), "e1", "v3")),
	})
	if keyOf(got) != "svc|owner" || res != ingest.ResolvedUnchanged || j.calls != 0 {
		t.Fatalf("got %s (%s, %d judge calls), want untouched with no judge", keyOf(got), res, j.calls)
	}
}

// TestRekeyerJudge pins when the judge is asked and what its answer does.
func TestRekeyerJudge(t *testing.T) {
	policy := from(fact("user", "agent_dispatch_approval_policy", "ask first", t0), "e1", "v3")
	in := from(fact("user", "agent_dispatch_approval_preference", "ask before dispatching", t1), "e2", "v3")
	cands := []ingest.Candidate{live("c1", policy), live("c2", from(fact("other", "agent_dispatch_approval_policy", "x", t0), "e1", "v3"))}

	t.Run("pick rekeys to the candidate's exact key", func(t *testing.T) {
		j := &stubJudge{pick: 0}
		got, res := ingest.Rekeyer{Judge: j}.Resolve(context.Background(), in, cands)
		if keyOf(got) != "user|agent_dispatch_approval_policy" || res != ingest.ResolvedJudged {
			t.Fatalf("got %s (%s)", keyOf(got), res)
		}
		if len(j.options) != 1 || j.options[0].Subject != "user" {
			t.Fatalf("judge options = %+v, want only the same-subject candidate", j.options)
		}
		if got.Statement != in.Statement || got.Object != in.Object {
			t.Fatal("rekey must not change the statement or object")
		}
	})
	t.Run("none leaves the fact alone", func(t *testing.T) {
		got, res := ingest.Rekeyer{Judge: &stubJudge{pick: -1}}.Resolve(context.Background(), in, cands)
		if keyOf(got) != keyOf(in) || res != ingest.ResolvedUnchanged {
			t.Fatalf("got %s (%s)", keyOf(got), res)
		}
	})
	t.Run("failure is fail-safe", func(t *testing.T) {
		got, res := ingest.Rekeyer{Judge: &stubJudge{pick: 0, err: errors.New("timeout")}}.Resolve(context.Background(), in, cands)
		if keyOf(got) != keyOf(in) || res != ingest.ResolvedJudgeFailed {
			t.Fatalf("got %s (%s)", keyOf(got), res)
		}
	})
	t.Run("out-of-range pick is none", func(t *testing.T) {
		got, _ := ingest.Rekeyer{Judge: &stubJudge{pick: 7}}.Resolve(context.Background(), in, cands)
		if keyOf(got) != keyOf(in) {
			t.Fatalf("got %s", keyOf(got))
		}
	})
	t.Run("no judge configured", func(t *testing.T) {
		got, res := ingest.Rekeyer{}.Resolve(context.Background(), in, cands)
		if keyOf(got) != keyOf(in) || res != ingest.ResolvedUnchanged {
			t.Fatalf("got %s (%s)", keyOf(got), res)
		}
	})
}

// TestRekeyerNeverAsksAboutSiblingsOrManyValues: candidates from the same
// event, many-valued facts, and retractions never reach the judge.
func TestRekeyerNeverAsksAboutSiblingsOrManyValues(t *testing.T) {
	sameEvent := from(fact("user", "editor", "nvim", t0), "e1", "v3")
	manyCand := many(from(fact("user", "uses_tool", "jq", t0), "e0", "v3"))
	for name, tc := range map[string]struct {
		in    memory.SemanticFact
		cands []ingest.Candidate
	}{
		"candidate from the same event": {from(fact("user", "preferred_editor", "nvim", t0), "e1", "v3"), []ingest.Candidate{live("c1", sameEvent)}},
		"many-valued candidate":         {from(fact("user", "uses", "fd", t1), "e2", "v3"), []ingest.Candidate{live("c1", manyCand)}},
		"many-valued fact":              {many(from(fact("user", "uses", "fd", t1), "e2", "v3")), []ingest.Candidate{live("c1", from(fact("user", "tool", "fd", t0), "e0", "v3"))}},
		"retraction":                    {from(fact("user", "preferred_editor", "", t1), "e2", "v3"), []ingest.Candidate{live("c1", from(fact("user", "editor", "nvim", t0), "e0", "v3"))}},
		"closed candidate":              {from(fact("user", "preferred_editor", "vim", t1), "e2", "v3"), []ingest.Candidate{closed("c1", from(fact("user", "editor", "nvim", t0), "e0", "v3"), t1)}},
	} {
		t.Run(name, func(t *testing.T) {
			j := &stubJudge{pick: 0}
			got, _ := ingest.Rekeyer{Judge: j}.Resolve(context.Background(), tc.in, tc.cands)
			if j.calls != 0 || keyOf(got) != keyOf(tc.in) {
				t.Fatalf("judge calls %d, key %s; want 0 calls and the key unchanged", j.calls, keyOf(got))
			}
		})
	}
}

// TestRekeyerResumeAdoptsEarlierRekey: if an earlier attempt already landed
// this exact fact under another key (same event, version, statement and
// object), the resolver adopts that key without asking the judge again, so
// a resume can't write a second copy.
func TestRekeyerResumeAdoptsEarlierRekey(t *testing.T) {
	in := from(fact("user", "agent_dispatch_approval_preference", "ask first", t1), "e2", "v3")
	earlier := in
	earlier.Subject, earlier.Predicate = "user", "agent_dispatch_approval_policy"
	earlier.ContentKey = memory.ContentKey("t1", earlier.Subject, earlier.Predicate, earlier.Object)
	j := &stubJudge{pick: -1}
	got, res := ingest.Rekeyer{Judge: j}.Resolve(context.Background(), in, []ingest.Candidate{live("w1", earlier)})
	if keyOf(got) != "user|agent_dispatch_approval_policy" || res != ingest.ResolvedResumed || j.calls != 0 {
		t.Fatalf("got %s (%s, %d judge calls), want the earlier key, resumed, no judge", keyOf(got), res, j.calls)
	}
}

// TestRekeyerCapsAndDedupesOptions: one option per candidate key (its
// latest head), at most MaxOptions, ranked by statement overlap.
func TestRekeyerCapsAndDedupesOptions(t *testing.T) {
	in := from(fact("proj", "status", "shipped to prod", t2), "e9", "v3")
	var cands []ingest.Candidate
	for i, p := range []string{"phase", "state", "stage", "progress", "milestone", "health", "owner", "phase"} {
		obj, at := "in review", t0
		if i == 7 {
			obj, at = "shipped", t1 // the phase key's latest head
		}
		cands = append(cands, live(p+string(rune('a'+i)), from(fact("proj", p, obj, at), "e"+string(rune('a'+i)), "v3")))
	}
	j := &stubJudge{pick: -1}
	ingest.Rekeyer{Judge: j, MaxOptions: 3}.Resolve(context.Background(), in, cands)
	if len(j.options) != 3 {
		t.Fatalf("options = %d, want 3", len(j.options))
	}
	seen := map[string]bool{}
	for _, o := range j.options {
		if seen[o.Predicate] {
			t.Fatalf("duplicate key %s among options", o.Predicate)
		}
		seen[o.Predicate] = true
	}
	if j.options[0].Predicate != "phase" || j.options[0].Object != "shipped" {
		t.Fatalf("first option = %+v, want the phase head sharing the most words (shipped)", j.options[0])
	}
}

// TestRekeyerNormalizationKeepsMeaningfulCharacters: normalization folds
// only case, whitespace, '_' and '-'. Keys that differ in any other
// character (non-ASCII text, "C++" vs "C", punctuation) are different keys,
// and a key that folds to nothing never matches.
func TestRekeyerNormalizationKeepsMeaningfulCharacters(t *testing.T) {
	for name, tc := range map[string]struct{ cand, in [2]string }{
		"different non-ASCII predicates": {[2]string{"用户", "首选编辑器"}, [2]string{"用户", "默认外壳"}},
		"C++ is not C":                   {[2]string{"lang", "C"}, [2]string{"lang", "C++"}},
		"punctuation-only keys":          {[2]string{"svc", "?!"}, [2]string{"svc", "…"}},
		"dotted versus plain":            {[2]string{"svc", "v1.2"}, [2]string{"svc", "v12"}},
	} {
		t.Run(name, func(t *testing.T) {
			cand := from(fact(tc.cand[0], tc.cand[1], "a", t0), "e1", "v3")
			in := from(fact(tc.in[0], tc.in[1], "b", t1), "e2", "v3")
			got, res := ingest.Rekeyer{}.Resolve(context.Background(), in, []ingest.Candidate{live("c1", cand)})
			if keyOf(got) != keyOf(in) || res != ingest.ResolvedUnchanged {
				t.Fatalf("got %s (%s), want %s unchanged", keyOf(got), res, keyOf(in))
			}
		})
	}
	// Non-ASCII keys still fold case and separators.
	cand := from(fact("Über Tool", "Default-Mode", "a", t0), "e1", "v3")
	in := from(fact("über tool", "default mode", "b", t1), "e2", "v3")
	if got, res := (ingest.Rekeyer{}).Resolve(context.Background(), in, []ingest.Candidate{live("c1", cand)}); res != ingest.ResolvedNormalized || keyOf(got) != "Über Tool|Default-Mode" {
		t.Fatalf("got %s (%s), want Über Tool|Default-Mode normalized", keyOf(got), res)
	}
}

// TestRekeyerPredicateOverlapGate: with MinPredicateOverlap set, the judge
// is asked only when some option's predicate shares enough words with the
// fact's, and a pick below the bar is ignored. Measured 2026-11-08: the
// judge's clear errors shared one weak word at most (non_residual_bit_cost
// vs tail_bit_allocation).
func TestRekeyerPredicateOverlapGate(t *testing.T) {
	cands := func(preds ...string) []ingest.Candidate {
		var out []ingest.Candidate
		for i, p := range preds {
			out = append(out, live(p, from(fact("svc", p, "v"+string(rune('0'+i)), t0), "e"+string(rune('a'+i)), "v3")))
		}
		return out
	}
	t.Run("no option overlaps: the judge isn't asked", func(t *testing.T) {
		j := &stubJudge{pick: 0}
		in := from(fact("svc", "non_residual_bit_cost", "7 kB", t1), "e9", "v3")
		got, _ := ingest.Rekeyer{Judge: j, MinPredicateOverlap: 0.25}.Resolve(context.Background(), in, cands("tail_bit_allocation"))
		if j.calls != 0 || keyOf(got) != keyOf(in) {
			t.Fatalf("judge calls %d, key %s; want 0 and unchanged", j.calls, keyOf(got))
		}
	})
	t.Run("a pick below the bar is ignored", func(t *testing.T) {
		j := &stubJudge{pick: 1} // the weak option
		in := from(fact("svc", "deployed_revision", "abc", t1), "e9", "v3")
		got, _ := ingest.Rekeyer{Judge: j, MinPredicateOverlap: 0.25}.Resolve(context.Background(), in, cands("deployed_version", "build_metadata"))
		if j.calls != 1 || keyOf(got) != keyOf(in) {
			t.Fatalf("judge calls %d, key %s; want 1 call and the key unchanged", j.calls, keyOf(got))
		}
	})
	t.Run("a pick above the bar rekeys", func(t *testing.T) {
		j := &stubJudge{pick: 0}
		in := from(fact("svc", "deployed_revision", "abc", t1), "e9", "v3")
		got, res := ingest.Rekeyer{Judge: j, MinPredicateOverlap: 0.25}.Resolve(context.Background(), in, cands("deployed_version", "build_metadata"))
		if keyOf(got) != "svc|deployed_version" || res != ingest.ResolvedJudged {
			t.Fatalf("got %s (%s), want svc|deployed_version judged", keyOf(got), res)
		}
	})
}
