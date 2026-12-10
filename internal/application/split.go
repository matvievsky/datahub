package application

import (
	"math/rand"
	"sort"
)

// Target shares of the train/val/test splits (spec §9.1: 80/10/10 guideline).
const (
	SplitTrainPct = 80
	SplitValPct   = 10
	SplitTestPct  = 10
)

// SplitAssignment — deterministic group_key → split mapping
// (train/val/test). Each group belongs wholly to exactly one split.
type SplitAssignment map[string]string

// SplitTotals — group and record counts per split.
type SplitTotals struct {
	TrainGroups  int
	ValGroups    int
	TestGroups   int
	TrainRecords int
	ValRecords   int
	TestRecords  int
	TotalRecords int
}

// AssignSplits distributes group_keys across train/val/test so record
// counts approach the target 80/10/10 shares (spec §9.1).
//
// Guarantees:
//   - each group lands wholly in exactly one split — an incident is not
//     "sprinkled" across train/val/test (no leakage of similar examples);
//   - the result depends only on (group set, records per group, seed):
//     keys are sorted (canonical input order, independent of DB order),
//     the permutation is a seeded PRNG, distribution is greedy by largest
//     deficit (target - assigned; ties prefer train > val > test);
//   - two runs with the same input and seed give a byte-identical result
//     (unit tests + sha256 comparison of CLI output files).
//
// Target record counts use integer arithmetic (total * pct / 100); the
// rounding remainder goes to the test split.
func AssignSplits(groupKeys []string, recordCounts map[string]int, seed int64) SplitAssignment {
	keys := make([]string, len(groupKeys))
	copy(keys, groupKeys)
	sort.Strings(keys) // canonical order: permutation independent of input order
	total := 0
	for _, k := range keys {
		total += recordCounts[k]
	}
	rng := rand.New(rand.NewSource(seed))
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	targetTrain := total * SplitTrainPct / 100
	targetVal := total * SplitValPct / 100
	targetTest := total - targetTrain - targetVal // rounding remainder → test

	targets := [3]int{targetTrain, targetVal, targetTest}
	names := [3]string{"train", "val", "test"}
	assigned := [3]int{}
	out := make(SplitAssignment, len(keys))
	for _, k := range keys {
		best, bestDeficit := 0, targets[0]-assigned[0]
		for i := 1; i < 3; i++ {
			if d := targets[i] - assigned[i]; d > bestDeficit {
				best, bestDeficit = i, d
			}
		}
		out[k] = names[best]
		assigned[best] += recordCounts[k]
	}
	return out
}

// Totals counts groups and records per split.
func (a SplitAssignment) Totals(recordCounts map[string]int) SplitTotals {
	t := SplitTotals{}
	for k, split := range a {
		c := recordCounts[k]
		t.TotalRecords += c
		switch split {
		case "train":
			t.TrainGroups++
			t.TrainRecords += c
		case "val":
			t.ValGroups++
			t.ValRecords += c
		case "test":
			t.TestGroups++
			t.TestRecords += c
		}
	}
	return t
}
