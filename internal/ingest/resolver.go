package ingest

import (
	"context"
	"regexp"
	"sort"
	"strings"

	"github.com/ryanthedev/engram/internal/memory"
)

// KeyResolver runs before the Reconciler and may rekey a fact to the exact
// subject+predicate of a live candidate that states the same attribute, so
// rule 4 can supersede it. RuleReconciler only ever matches exact keys, so a
// paraphrased key ("located at" vs "located_at", "engram" vs "Engram")
// otherwise sits beside the old value forever (domod #127). Rekeying keeps a
// chain under one key, which every key-based invariant (valid-time
// neighbors, sweep rule (d), closeSupersededEdge) assumes.
type KeyResolver interface {
	// Resolve returns the fact, possibly with a new Subject, Predicate and
	// ContentKey, and how it was resolved. It never fails: a problem keeps
	// the extracted key.
	Resolve(ctx context.Context, fact memory.SemanticFact, candidates []Candidate) (memory.SemanticFact, Resolution)
}

// Resolution says how a KeyResolver treated a fact.
type Resolution string

const (
	// ResolvedUnchanged kept the extracted key.
	ResolvedUnchanged Resolution = "unchanged"
	// ResolvedNormalized adopted a live key that differs only in case,
	// punctuation or spacing.
	ResolvedNormalized Resolution = "normalized"
	// ResolvedResumed adopted the key an earlier attempt already landed this
	// exact fact under.
	ResolvedResumed Resolution = "resumed"
	// ResolvedJudged adopted the key the judge said states the same attribute.
	ResolvedJudged Resolution = "judged"
	// ResolvedJudgeFailed kept the extracted key because the judge failed.
	ResolvedJudgeFailed Resolution = "judge_failed"
)

// KeyJudge decides whether fact states the same attribute of the same
// subject as one of options. It returns that option's index, or -1 for none.
// Implementations should answer -1 when unsure: a wrong match retires a
// true fact.
type KeyJudge interface {
	SameAttribute(ctx context.Context, fact memory.SemanticFact, options []memory.SemanticFact) (int, error)
}

// DefaultMaxJudgeOptions caps how many candidate keys one judge call sees.
const DefaultMaxJudgeOptions = 6

// Rekeyer is the KeyResolver: deterministic normalization and a resume
// check always, and a KeyJudge for paraphrases when Judge is set. It acts
// only when no live candidate already holds the fact's exact key, so exact
// matches (and DW-2.7's in-batch determinism) are untouched. In order:
//
//  1. Normalization: a live candidate whose canonical subject and predicate
//     (lowercase [a-z0-9]+ tokens joined by "_") equal the fact's → adopt
//     its spelling. Ties go to the latest head.
//  2. Resume: a live candidate from the same event and extractor version
//     with the identical statement and object under another key is this
//     fact, rekeyed by an earlier attempt → adopt that key.
//  3. Judge: for a single-valued, non-retraction fact, the live candidates
//     with the same canonical subject and a different predicate, excluding
//     same-event siblings and many-valued keys, one per key, ranked by
//     statement overlap and capped at MaxOptions. A pick adopts that key;
//     none or a failure keeps the extracted key (fail-safe).
type Rekeyer struct {
	Judge      KeyJudge
	MaxOptions int
	// MinPredicateOverlap, when > 0, gates the judge on the predicates'
	// shared content words (Jaccard, after dropping stop words and a plural
	// "s"): the judge is asked only if some option reaches it, and a pick
	// below it is ignored. The options themselves are unchanged, so the
	// judge still sees the full context. Measured 2026-11-08 on replayed
	// history: 0.25 removed every clear error among 99 judged rekeys while
	// keeping 49 of 75 correct ones (the threshold was chosen on that set).
	MinPredicateOverlap float64
}

var _ KeyResolver = Rekeyer{}

// Resolve implements KeyResolver.
func (r Rekeyer) Resolve(ctx context.Context, f memory.SemanticFact, candidates []Candidate) (memory.SemanticFact, Resolution) {
	var pool []*Candidate
	for i := range candidates {
		c := &candidates[i]
		if c.Fact.TenantID != f.TenantID || !isLive(c.Fact) {
			continue
		}
		if c.Fact.Subject == f.Subject && c.Fact.Predicate == f.Predicate {
			return f, ResolvedUnchanged
		}
		pool = append(pool, c)
	}

	subj, pred := canonicalKeyPart(f.Subject), canonicalKeyPart(f.Predicate)
	if subj == "" || pred == "" {
		return f, ResolvedUnchanged // nothing meaningful to match on
	}
	var norm *Candidate
	for _, c := range pool {
		if canonicalKeyPart(c.Fact.Subject) == subj && canonicalKeyPart(c.Fact.Predicate) == pred && laterHead(c, norm) {
			norm = c
		}
	}
	if norm != nil {
		return rekey(f, norm.Fact), ResolvedNormalized
	}

	for _, c := range pool {
		if c.Fact.ExtractorVersion == f.ExtractorVersion && sharesSource(c.Fact, f) &&
			c.Fact.Statement == f.Statement && c.Fact.Object == f.Object {
			return rekey(f, c.Fact), ResolvedResumed
		}
	}

	if r.Judge == nil || f.Object == "" || f.Cardinality == memory.CardinalityMany {
		return f, ResolvedUnchanged
	}
	options := r.judgeOptions(f, subj, pred, pool)
	if len(options) == 0 {
		return f, ResolvedUnchanged
	}
	facts := make([]memory.SemanticFact, len(options))
	for i, c := range options {
		facts[i] = c.Fact
	}
	passes := func(c *Candidate) bool {
		return r.MinPredicateOverlap <= 0 || predicateOverlap(f.Predicate, c.Fact.Predicate) >= r.MinPredicateOverlap
	}
	anyPasses := false
	for _, c := range options {
		anyPasses = anyPasses || passes(c)
	}
	if !anyPasses {
		return f, ResolvedUnchanged
	}
	pick, err := r.Judge.SameAttribute(ctx, f, facts)
	if err != nil {
		return f, ResolvedJudgeFailed
	}
	if pick < 0 || pick >= len(options) || !passes(options[pick]) {
		return f, ResolvedUnchanged
	}
	return rekey(f, options[pick].Fact), ResolvedJudged
}

// judgeOptions picks the candidates the judge may match f to.
func (r Rekeyer) judgeOptions(f memory.SemanticFact, subj, pred string, pool []*Candidate) []*Candidate {
	manyKey := map[string]bool{}
	for _, c := range pool {
		if c.Fact.Cardinality == memory.CardinalityMany {
			manyKey[c.Fact.Subject+"\x00"+c.Fact.Predicate] = true
		}
	}
	heads := map[string]*Candidate{}
	for _, c := range pool {
		k := c.Fact.Subject + "\x00" + c.Fact.Predicate
		if canonicalKeyPart(c.Fact.Subject) != subj || canonicalKeyPart(c.Fact.Predicate) == pred ||
			manyKey[k] || sharesSource(c.Fact, f) {
			continue
		}
		if laterHead(c, heads[k]) {
			heads[k] = c
		}
	}
	words := statementTokens(f.Statement + " " + f.Object)
	overlap := func(c *Candidate) int {
		n := 0
		for w := range statementTokens(c.Fact.Statement + " " + c.Fact.Object) {
			if words[w] {
				n++
			}
		}
		return n
	}
	out := make([]*Candidate, 0, len(heads))
	for _, c := range heads {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if oi, oj := overlap(out[i]), overlap(out[j]); oi != oj {
			return oi > oj
		}
		return out[i].ID < out[j].ID
	})
	max := r.MaxOptions
	if max <= 0 {
		max = DefaultMaxJudgeOptions
	}
	if len(out) > max {
		out = out[:max]
	}
	return out
}

// rekey gives f the key of to, keeping f's object and statement.
func rekey(f, to memory.SemanticFact) memory.SemanticFact {
	f.Subject, f.Predicate = to.Subject, to.Predicate
	f.ContentKey = memory.ContentKey(f.TenantID, f.Subject, f.Predicate, f.Object)
	return f
}

func sharesSource(a, b memory.SemanticFact) bool {
	for _, x := range a.SourceIDs {
		for _, y := range b.SourceIDs {
			if x == y {
				return true
			}
		}
	}
	return false
}

var (
	keySepRE   = regexp.MustCompile(`[\s_-]+`)
	keyTokenRE = regexp.MustCompile(`[\p{L}\p{N}]+`)
)

// canonicalKeyPart folds only case, whitespace, '_' and '-': "Located At" and
// "located_at" both become "located_at". Every other character is kept, so
// keys that differ in non-ASCII text, symbols ("C++" vs "C") or punctuation
// stay different keys. A key that folds to nothing returns "" and never
// matches (see Resolve).
func canonicalKeyPart(s string) string {
	return strings.Trim(keySepRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "_"), "_")
}

// predicateOverlap is the Jaccard similarity of two predicates' content
// words: lowercase letter/digit runs, stop words dropped, a plural "s" on
// words longer than 3 trimmed.
func predicateOverlap(a, b string) float64 {
	wa, wb := predicateWords(a), predicateWords(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(wa)+len(wb)-inter)
}

func predicateWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range keyTokenRE.FindAllString(strings.ToLower(s), -1) {
		if stopWords[t] || predicateStopWords[t] {
			continue
		}
		if len(t) > 3 && strings.HasSuffix(t, "s") {
			t = strings.TrimSuffix(t, "s")
		}
		out[t] = true
	}
	return out
}

var predicateStopWords = map[string]bool{"has": true, "have": true, "uses": true, "use": true, "does": true, "not": true, "be": true}

var stopWords = map[string]bool{"the": true, "a": true, "an": true, "of": true, "to": true, "is": true, "in": true,
	"for": true, "on": true, "and": true, "with": true, "by": true, "at": true, "as": true, "it": true, "its": true}

func statementTokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range keyTokenRE.FindAllString(strings.ToLower(s), -1) {
		if !stopWords[t] {
			out[t] = true
		}
	}
	return out
}
