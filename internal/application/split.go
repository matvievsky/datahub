package application

import (
	"math/rand"
	"sort"
)

// Целевые доли выборок train/val/test (ТЗ §9.1: ориентир 80/10/10).
const (
	SplitTrainPct = 80
	SplitValPct   = 10
	SplitTestPct  = 10
)

// SplitAssignment — детерминированное соответствие group_key → split
// (train/val/test). Каждая группа целиком принадлежит ровно одной выборке.
type SplitAssignment map[string]string

// SplitTotals — числа групп и записей по выборкам.
type SplitTotals struct {
	TrainGroups  int
	ValGroups    int
	TestGroups   int
	TrainRecords int
	ValRecords   int
	TestRecords  int
	TotalRecords int
}

// AssignSplits раскладывает group_key по train/val/test так, чтобы число
// записей в выборках приближалось к целевым долям 80/10/10 (ТЗ §9.1).
//
// Гарантии:
//   - каждая группа целиком попадает ровно в одну выборку — исходный инцидент
//     не «рассыпается» между train/val/test (нет утечки похожих примеров);
//   - результат зависит только от (множества групп, числа записей в группе,
//     seed): ключи сортируются (канонический порядок входа, независимый от
//     порядка в БД), перестановка — ГСЧ с фиксированным seed, распределение —
//     жадное по наибольшему недобору (target - assigned; при равенстве
//     приоритет train > val > test);
//   - два запуска с одинаковым входом и seed дают побайтово идентичный
//     результат (юнит-тесты + сравнение sha256 выходных файлов CLI).
//
// Целевые числа записей считаются в целочисленной арифметике
// (total * pct / 100); остаток от округления добавляется к test-выборке.
func AssignSplits(groupKeys []string, recordCounts map[string]int, seed int64) SplitAssignment {
	keys := make([]string, len(groupKeys))
	copy(keys, groupKeys)
	sort.Strings(keys) // канонический порядок: перестановка не зависит от входного порядка
	total := 0
	for _, k := range keys {
		total += recordCounts[k]
	}
	rng := rand.New(rand.NewSource(seed))
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	targetTrain := total * SplitTrainPct / 100
	targetVal := total * SplitValPct / 100
	targetTest := total - targetTrain - targetVal // остаток округления → test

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

// Totals считает числа групп и записей по выборкам.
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
