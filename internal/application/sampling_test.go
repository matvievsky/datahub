package application

import (
	"math/rand"
	"reflect"
	"testing"
)

// intSlice — AUX: срез целых 0..n-1 (стабильный вход для RandomSelect).
func intSlice(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

func TestRandomSelectDeterministic(t *testing.T) {
	recs := intSlice(1000)
	r1 := RandomSelect(recs, 50, rand.New(rand.NewSource(7)))
	r2 := RandomSelect(recs, 50, rand.New(rand.NewSource(7)))
	if !reflect.DeepEqual(r1, r2) {
		t.Fatal("одинаковый seed — разная выборка")
	}
	if len(r1) != 50 {
		t.Fatalf("len=%d, want 50", len(r1))
	}
	seen := make(map[int]bool, len(r1))
	for _, v := range r1 {
		if seen[v] {
			t.Fatal("в выборке есть дубликаты")
		}
		seen[v] = true
	}
	// Исходный срез не изменён.
	if recs[0] != 0 || recs[999] != 999 {
		t.Fatal("исходный срез изменён")
	}
}

func TestRandomSelectEdges(t *testing.T) {
	recs := intSlice(10)
	if got := RandomSelect(recs, 0, rand.New(rand.NewSource(1))); len(got) != 0 {
		t.Fatalf("n=0: len=%d, want 0", len(got))
	}
	if got := RandomSelect(recs, 100, rand.New(rand.NewSource(1))); len(got) != 10 {
		t.Fatalf("n>len: len=%d, want 10", len(got))
	}
	if got := RandomSelect[int](nil, 5, rand.New(rand.NewSource(1))); len(got) != 0 {
		t.Fatalf("nil-вход: len=%d, want 0", len(got))
	}
}

func TestStratifiedSelectDeterministic(t *testing.T) {
	type rec struct {
		id    int
		label *string
	}
	lab := func(s string) *string { return &s }
	recs := make([]rec, 0, 300)
	for i := 0; i < 300; i++ {
		switch i % 3 {
		case 0:
			recs = append(recs, rec{id: i, label: lab("a")})
		case 1:
			recs = append(recs, rec{id: i, label: lab("b")})
		default:
			recs = append(recs, rec{id: i, label: nil}) // без метки — отдельный страт
		}
	}
	r1 := StratifiedSelect(recs, 60, rand.New(rand.NewSource(3)), func(r rec) *string { return r.label })
	r2 := StratifiedSelect(recs, 60, rand.New(rand.NewSource(3)), func(r rec) *string { return r.label })
	if !reflect.DeepEqual(r1, r2) {
		t.Fatal("одинаковый seed — разная выборка")
	}
	if len(r1) != 60 {
		t.Fatalf("len=%d, want 60", len(r1))
	}
}

func TestStratifiedSelectLargestRemainder(t *testing.T) {
	type rec struct {
		id    int
		label *string
	}
	lab := func(s string) *string { return &s }
	// Страты: a=60, b=30, без метки=10; n=5.
	// Квоты: floor(5*60/100)=3 (a), floor(5*30/100)=1 (b), floor(5*10/100)=0 (""),
	// остаётся 1 место; остатки: a=0, b=50, ""=50 — ничью решает ключ ("" < "b"),
	// место достаётся страту без метки. Итог: a=3, b=1, ""=1.
	recs := make([]rec, 0, 100)
	for i := 0; i < 60; i++ {
		recs = append(recs, rec{id: i, label: lab("a")})
	}
	for i := 60; i < 90; i++ {
		recs = append(recs, rec{id: i, label: lab("b")})
	}
	for i := 90; i < 100; i++ {
		recs = append(recs, rec{id: i, label: nil})
	}
	got := StratifiedSelect(recs, 5, rand.New(rand.NewSource(1)), func(r rec) *string { return r.label })
	ta, tb, tu := 0, 0, 0
	for _, r := range got {
		switch {
		case r.label == nil:
			tu++
		case *r.label == "a":
			ta++
		case *r.label == "b":
			tb++
		}
	}
	if ta != 3 || tb != 1 || tu != 1 {
		t.Fatalf("квоты a=%d b=%d unlabeled=%d, want 3/1/1", ta, tb, tu)
	}
}

func TestStratifiedSelectSmallStratum(t *testing.T) {
	type rec struct {
		id    int
		label *string
	}
	lab := func(s string) *string { return &s }
	// a=2, b=1, c=97; n=50: квоты 1/0/48, одно место остаётся;
	// остатки b=50, c=50 — ничью решает ключ ("b" < "c"), место достаётся b.
	recs := make([]rec, 0, 100)
	for i := 0; i < 2; i++ {
		recs = append(recs, rec{id: i, label: lab("a")})
	}
	recs = append(recs, rec{id: 2, label: lab("b")})
	for i := 3; i < 100; i++ {
		recs = append(recs, rec{id: i, label: lab("c")})
	}
	got := StratifiedSelect(recs, 50, rand.New(rand.NewSource(1)), func(r rec) *string { return r.label })
	ta, tb, tc := 0, 0, 0
	for _, r := range got {
		switch *r.label {
		case "a":
			ta++
		case "b":
			tb++
		case "c":
			tc++
		}
	}
	if ta != 1 || tb != 1 || tc != 48 {
		t.Fatalf("квоты a=%d b=%d c=%d, want 1/1/48", ta, tb, tc)
	}
}

func TestStratifiedSelectAllRecords(t *testing.T) {
	recs := []string{"x", "y", "z"}
	got := StratifiedSelect(recs, 10, rand.New(rand.NewSource(1)), nil)
	if len(got) != 3 {
		t.Fatalf("len=%d, want 3 (n >= total — полная выборка)", len(got))
	}
}
