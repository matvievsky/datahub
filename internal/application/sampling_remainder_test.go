package application

// Phase 6 (PLAN.md "Own tests", unit): edge coverage of the largest-
// remainder method — remainder ties between strata (tie-break by label
// name ascending) and the case where the remainder winner is the
// unlabeled stratum (empty key sorts first).

import (
	"math/rand"
	"testing"
)

type remRec struct {
	id    int
	label *string
}

func TestStratifiedSelectRemainderTieBreak(t *testing.T) {
	lab := func(s string) *string { return &s }
	// Strata: a=3, b=3, c=4 (total=10), n=3.
	// Quotas: floor(3*3/10)=0 (a), 0 (b), floor(3*4/10)=1 (c); 2 seats left.
	// Remainders: a=9, b=9, c=2 — a and b tie on remainder;
	// tie-break by key (asc) → seats go to a and b. Result: 1/1/1.
	// (With an unstable tie-break, c could win both seats.)
	var recs []remRec
	for i := 0; i < 3; i++ {
		recs = append(recs, remRec{id: i, label: lab("a")})
	}
	for i := 3; i < 6; i++ {
		recs = append(recs, remRec{id: i, label: lab("b")})
	}
	for i := 6; i < 10; i++ {
		recs = append(recs, remRec{id: i, label: lab("c")})
	}
	labelOf := func(r remRec) *string { return r.label }
	got := StratifiedSelect(recs, 3, rand.New(rand.NewSource(7)), labelOf)
	if len(got) != 3 {
		t.Fatalf("len=%d, want 3", len(got))
	}
	counts := map[string]int{}
	for _, r := range got {
		counts[*r.label]++
	}
	if counts["a"] != 1 || counts["b"] != 1 || counts["c"] != 1 {
		t.Fatalf("quotas a=%d b=%d c=%d, want 1/1/1 (tie by remainder broken by key)", counts["a"], counts["b"], counts["c"])
	}
	// Determinism: same seed → same slice.
	got2 := StratifiedSelect(recs, 3, rand.New(rand.NewSource(7)), labelOf)
	for i := range got {
		if got[i].id != got2[i].id {
			t.Fatalf("non-deterministic at position %d: %d != %d", i, got[i].id, got2[i].id)
		}
	}
}

func TestStratifiedSelectTieUnlabeledFirst(t *testing.T) {
	lab := func(s string) *string { return &s }
	// Strata: unlabeled=5, x=5 (total=10), n=1: quotas 0/0, 1 seat left;
	// remainders equal (5 and 5) — the empty label sorts first,
	// the seat goes to the unlabeled stratum.
	var recs []remRec
	for i := 0; i < 5; i++ {
		recs = append(recs, remRec{id: i, label: nil})
	}
	for i := 5; i < 10; i++ {
		recs = append(recs, remRec{id: i, label: lab("x")})
	}
	got := StratifiedSelect(recs, 1, rand.New(rand.NewSource(1)), func(r remRec) *string { return r.label })
	if len(got) != 1 {
		t.Fatalf("len=%d, want 1", len(got))
	}
	if got[0].label != nil {
		t.Errorf("seat went to a labeled stratum (id=%d), want unlabeled (tie → key asc)", got[0].id)
	}
}
