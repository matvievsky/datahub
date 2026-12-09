package application

// Фаза 6 (PLAN.md «Собственные тесты», unit): edge-покрытие метода
// наибольших остатков — равенство остатков между стратами (tie-break по
// имени метки по возрастанию) и случай, когда выигрывающий по остатку
// страт — страт без метки (пустой ключ сортируется первым).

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
	// Страты: a=3, b=3, c=4 (total=10), n=3.
	// Квоты: floor(3*3/10)=0 (a), 0 (b), floor(3*4/10)=1 (c); остаётся 2 места.
	// Остатки: a=9, b=9, c=2 — у a и b равен остатков;
	// tie-break по ключу (asc) → места достаются a и b. Итог: 1/1/1.
	// (При нестабильном tie-break место могло бы достаться c дважды.)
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
		t.Fatalf("квоты a=%d b=%d c=%d, want 1/1/1 (tie by remainder broken by key)", counts["a"], counts["b"], counts["c"])
	}
	// Детерминизм: тот же seed → тот же срез.
	got2 := StratifiedSelect(recs, 3, rand.New(rand.NewSource(7)), labelOf)
	for i := range got {
		if got[i].id != got2[i].id {
			t.Fatalf("non-deterministic at position %d: %d != %d", i, got[i].id, got2[i].id)
		}
	}
}

func TestStratifiedSelectTieUnlabeledFirst(t *testing.T) {
	lab := func(s string) *string { return &s }
	// Страты: без метки=5, x=5 (total=10), n=1: квоты 0/0, остаётся 1 место;
	// остатки равны (5 и 5) — пустая метка сортируется первой по строке,
	// место достаётся страту без метки.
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
		t.Errorf("место досталось страту с меткой (id=%d), want без метки (tie → key asc)", got[0].id)
	}
}
