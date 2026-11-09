package worker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ryanthedev/engram/internal/ingest"
	"github.com/ryanthedev/engram/internal/memory"
)

// scriptedJudge answers each SameAttribute call from picks in turn (then -1).
type scriptedJudge struct{ picks []int }

func (j *scriptedJudge) SameAttribute(context.Context, memory.SemanticFact, []memory.SemanticFact) (int, error) {
	if len(j.picks) == 0 {
		return -1, nil
	}
	p := j.picks[0]
	j.picks = j.picks[1:]
	return p, nil
}

func liveObjects(f *fakeStore, subject string) map[string]string {
	out := map[string]string{}
	for _, fc := range f.allFacts() {
		if fc.Subject == subject && fc.InvalidAt == nil && fc.ExpiredAt == nil {
			out[fc.Predicate] = fc.Object
		}
	}
	return out
}

// TestWorkerNormalizedKeySupersedes: "default k" from a later event lands
// under the existing "default_k" key and supersedes it (normalization is on
// by default, no judge).
func TestWorkerNormalizedKeySupersedes(t *testing.T) {
	f := newFakeStore()
	w, _ := newTestWorker(f, "v1")
	mustProcess(t, f, w, event("ev-1", factLine("svc", "default_k", "5", tv0)))
	mustProcess(t, f, w, event("ev-2", factLine("svc", "default k", "10", tv1)))
	if got := liveObjects(f, "svc"); len(got) != 1 || got["default_k"] != "10" {
		t.Fatalf("live = %v, want only default_k = 10", got)
	}
	if w.Metrics.KeysRekeyed.Load() != 1 {
		t.Errorf("KeysRekeyed = %d, want 1", w.Metrics.KeysRekeyed.Load())
	}
}

// TestWorkerJudgedKeySupersedes: with a judge, a paraphrased predicate from
// a later event joins the existing key and supersedes it; an older one
// joins as history (late arrival) and leaves the live head alone.
func TestWorkerJudgedKeySupersedes(t *testing.T) {
	f := newFakeStore()
	w, _ := newTestWorker(f, "v1")
	w.UseKeyResolver(ingest.Rekeyer{Judge: &scriptedJudge{picks: []int{0, 0}}})
	mustProcess(t, f, w, event("ev-1", factLine("bun", "located_at", "/root/.bun/bin/bun", tv1)))
	mustProcess(t, f, w, event("ev-2", factLine("bun", "install_path", "/opt/homebrew/bin/bun", tv2)))
	if got := liveObjects(f, "bun"); len(got) != 1 || got["located_at"] != "/opt/homebrew/bin/bun" {
		t.Fatalf("live = %v, want only located_at = /opt/homebrew/bin/bun", got)
	}

	mustProcess(t, f, w, event("ev-3", factLine("bun", "binary_location", "/usr/local/bin/bun", tv0)))
	if got := liveObjects(f, "bun"); len(got) != 1 || got["located_at"] != "/opt/homebrew/bin/bun" {
		t.Fatalf("after an older paraphrase, live = %v, want the head untouched", got)
	}
	var history int
	for _, fc := range f.allFacts() {
		if fc.Subject == "bun" && fc.Predicate == "located_at" {
			history++
		}
	}
	if history != 3 {
		t.Fatalf("located_at chain has %d versions, want 3 (the older fact joins as history)", history)
	}
}

// TestWorkerResumeAfterRekeyDoesNotDuplicate: a crash after a rekeyed fact
// lands but before the ledger records it must not write a second copy on
// resume, even when the judge would now answer differently.
func TestWorkerResumeAfterRekeyDoesNotDuplicate(t *testing.T) {
	f := newFakeStore()
	w, _ := newTestWorker(f, "v1")
	w.UseKeyResolver(ingest.Rekeyer{Judge: &scriptedJudge{picks: []int{0}}}) // a second call answers none
	mustProcess(t, f, w, event("ev-1", factLine("bun", "located_at", "/root/.bun/bin/bun", tv1)))

	crash := errors.New("crash after write")
	f.hookOnce("create", func() {
		fired := false
		f.hooks["updateledger"] = func() error {
			if fired {
				return nil
			}
			fired = true
			return crash
		}
	})
	ev := event("ev-2", factLine("bun", "install_path", "/opt/homebrew/bin/bun", tv2))
	if _, err := f.Append(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if err := w.ProcessEvent(context.Background(), ev); !errors.Is(err, crash) {
		t.Fatalf("first attempt err = %v, want the injected crash", err)
	}
	if err := w.ProcessEvent(context.Background(), ev); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := liveObjects(f, "bun"); len(got) != 1 || got["located_at"] != "/opt/homebrew/bin/bun" {
		t.Fatalf("after resume, live = %v, want one located_at fact and no install_path copy", got)
	}
}
