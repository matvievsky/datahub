package application

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// genGroups — детерминированный тестовый набор: n групп по 4..8 записей.
func genGroups(n int) ([]string, map[string]int) {
	keys := make([]string, 0, n)
	counts := make(map[string]int, n)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("G-%04d", i)
		keys = append(keys, key)
		counts[key] = 4 + i%5
	}
	return keys, counts
}

func TestAssignSplitsDeterministic(t *testing.T) {
	keys, counts := genGroups(500)
	a1 := AssignSplits(keys, counts, 42)
	a2 := AssignSplits(keys, counts, 42)
	if !reflect.DeepEqual(a1, a2) {
		t.Fatal("одинаковый seed — разный результат")
	}
	// Порядок входа не важен: ключи сортируются внутри AssignSplits.
	shuffled := append([]string(nil), keys...)
	rng := rand.New(rand.NewSource(1))
	rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	a3 := AssignSplits(shuffled, counts, 42)
	if !reflect.DeepEqual(a1, a3) {
		t.Fatal("результат зависит от порядка входных ключей")
	}
}

func TestAssignSplitsGroupIntegrity(t *testing.T) {
	keys, counts := genGroups(500)
	a := AssignSplits(keys, counts, 42)
	if len(a) != len(keys) {
		t.Fatalf("len(assignment)=%d, want %d", len(a), len(keys))
	}
	for _, key := range keys {
		switch a[key] {
		case "train", "val", "test":
		default:
			t.Fatalf("группа %s получила некорректный split %q", key, a[key])
		}
	}
}

func TestAssignSplitsDifferentSeeds(t *testing.T) {
	keys, counts := genGroups(500)
	a1 := AssignSplits(keys, counts, 42)
	a2 := AssignSplits(keys, counts, 43)
	if reflect.DeepEqual(a1, a2) {
		t.Fatal("разные seed — одинаковый результат (подозрительно)")
	}
}

func TestAssignSplitsProportions(t *testing.T) {
	keys, counts := genGroups(500) // всего 3000 записей
	a := AssignSplits(keys, counts, 42)
	tot := a.Totals(counts)
	if tot.TrainGroups+tot.ValGroups+tot.TestGroups != len(keys) {
		t.Fatalf("число групп по выборкам не сходится: %d", tot.TrainGroups+tot.ValGroups+tot.TestGroups)
	}
	if tot.TrainRecords+tot.ValRecords+tot.TestRecords != tot.TotalRecords {
		t.Fatalf("число записей по выборкам не сходится с итогом: %d != %d",
			tot.TrainRecords+tot.ValRecords+tot.TestRecords, tot.TotalRecords)
	}
	if tot.TrainRecords == 0 || tot.ValRecords == 0 || tot.TestRecords == 0 {
		t.Fatalf("пустая выборка: %+v", tot)
	}
	// Жадное распределение по макс. недобору: отклонение от цели — не больше
	// двух максимальных размеров групп (группы целые, 4..8 записей).
	const tol = 16
	check := func(name string, got, target int) {
		if diff := got - target; diff > tol || diff < -tol {
			t.Errorf("%s: %d записей, цель %d (отклонение %d)", name, got, target, diff)
		}
	}
	targetTrain := tot.TotalRecords * SplitTrainPct / 100
	targetVal := tot.TotalRecords * SplitValPct / 100
	check("train", tot.TrainRecords, targetTrain)
	check("val", tot.ValRecords, targetVal)
	check("test", tot.TestRecords, tot.TotalRecords-targetTrain-targetVal)
}

func TestAssignSplitsEmpty(t *testing.T) {
	a := AssignSplits(nil, nil, 42)
	if len(a) != 0 {
		t.Fatal("пустой вход — непустое назначение")
	}
	if tot := a.Totals(nil); tot != (SplitTotals{}) {
		t.Fatalf("пустые итоги: %+v", tot)
	}
}

func TestAssignSplitsZeroCountGroup(t *testing.T) {
	keys := []string{"A", "B", "C"}
	counts := map[string]int{"A": 10, "B": 0, "C": 10}
	a := AssignSplits(keys, counts, 42)
	if len(a) != 3 {
		t.Fatalf("len(assignment)=%d, want 3", len(a))
	}
	if tot := a.Totals(counts); tot.TotalRecords != 20 {
		t.Fatalf("TotalRecords=%d, want 20", tot.TotalRecords)
	}
}
