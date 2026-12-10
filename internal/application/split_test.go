package application

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// genGroups — deterministic test set: n groups of 4..8 records.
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
		t.Fatal("same seed — different result")
	}
	// Input order does not matter: AssignSplits sorts keys internally.
	shuffled := append([]string(nil), keys...)
	rng := rand.New(rand.NewSource(1))
	rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	a3 := AssignSplits(shuffled, counts, 42)
	if !reflect.DeepEqual(a1, a3) {
		t.Fatal("result depends on input key order")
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
			t.Fatalf("group %s got invalid split %q", key, a[key])
		}
	}
}

func TestAssignSplitsDifferentSeeds(t *testing.T) {
	keys, counts := genGroups(500)
	a1 := AssignSplits(keys, counts, 42)
	a2 := AssignSplits(keys, counts, 43)
	if reflect.DeepEqual(a1, a2) {
		t.Fatal("different seeds — identical result (suspicious)")
	}
}

func TestAssignSplitsProportions(t *testing.T) {
	keys, counts := genGroups(500) // 3000 records total
	a := AssignSplits(keys, counts, 42)
	tot := a.Totals(counts)
	if tot.TrainGroups+tot.ValGroups+tot.TestGroups != len(keys) {
		t.Fatalf("group counts across splits do not add up: %d", tot.TrainGroups+tot.ValGroups+tot.TestGroups)
	}
	if tot.TrainRecords+tot.ValRecords+tot.TestRecords != tot.TotalRecords {
		t.Fatalf("record counts across splits do not match the total: %d != %d",
			tot.TrainRecords+tot.ValRecords+tot.TestRecords, tot.TotalRecords)
	}
	if tot.TrainRecords == 0 || tot.ValRecords == 0 || tot.TestRecords == 0 {
		t.Fatalf("empty split: %+v", tot)
	}
	// Greedy distribution by max deficit: deviation from target is at most
	// two largest group sizes (groups are whole, 4..8 records).
	const tol = 16
	check := func(name string, got, target int) {
		if diff := got - target; diff > tol || diff < -tol {
			t.Errorf("%s: %d records, target %d (deviation %d)", name, got, target, diff)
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
		t.Fatal("empty input — non-empty assignment")
	}
	if tot := a.Totals(nil); tot != (SplitTotals{}) {
		t.Fatalf("empty totals: %+v", tot)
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
