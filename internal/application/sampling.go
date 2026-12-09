package application

import (
	"math/rand"
	"sort"
)

// RandomSelect — детерминированная random-выборка: копия среза перемешивается
// ГСЧ с фиксированным seed, берётся префикс длиной min(n, len(recs)).
// Логика общая для HTTP API (GET /versions/{id}/sample) и CLI (datahub sample):
// вынесена в application, чтобы адаптеры не дублировали алгоритм.
// Исходный срез не изменяется.
func RandomSelect[T any](recs []T, n int, rng *rand.Rand) []T {
	pool := make([]T, len(recs))
	copy(pool, recs)
	rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if n > len(pool) {
		n = len(pool)
	}
	return pool[:n]
}

// StratifiedSelect — stratified-выборка по канонической метке (labelOf;
// записи без метки образуют отдельный страт с ключом "").
//
// Квоты — метод наибольших остатков (largest remainder):
// quota_i = floor(n * count_i / total), остаток r_i = (n * count_i) % total;
// недостающие места (n - sum(quotas)) передаются стратам с наибольшим остатком,
// при равенстве остатков порядок фиксируется по имени метки (пустая метка
// сортируется первой по строке). Внутри страта записи перемешиваются тем же ГСЧ,
// итоговый срез перемешивается ещё раз.
//
// Поведение при малом числе объектов в страте: квота floor(...) может быть 0;
// страт всё равно участвует в распределении остатков и может получить 1 место;
// take ограничивается размером страта (нельзя выбрать больше, чем есть).
//
// Результат полностью детерминирован: одинаковые входные данные + seed →
// побайтово одинаковый срез (порядок входа должен быть стабильным).
func StratifiedSelect[T any](recs []T, n int, rng *rand.Rand, labelOf func(T) *string) []T {
	total := len(recs)
	if n >= total {
		return RandomSelect(recs, n, rng)
	}
	type stratum struct {
		key  string
		rem  int
		recs []T
	}
	strata := make([]*stratum, 0, 8)
	index := make(map[string]*stratum, 8)
	for _, r := range recs {
		key := ""
		if labelOf != nil {
			if l := labelOf(r); l != nil {
				key = *l
			}
		}
		st, ok := index[key]
		if !ok {
			st = &stratum{key: key}
			index[key] = st
			strata = append(strata, st)
		}
		st.recs = append(st.recs, r)
	}
	quotas := make([]int, len(strata))
	seats := n
	for i, st := range strata {
		quotas[i] = n * len(st.recs) / total
		st.rem = (n * len(st.recs)) % total
		seats -= quotas[i]
	}
	order := make([]int, len(strata))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		sa, sb := strata[order[a]], strata[order[b]]
		if sa.rem != sb.rem {
			return sa.rem > sb.rem
		}
		return sa.key < sb.key
	})
	for i := 0; i < seats && i < len(order); i++ {
		quotas[order[i]]++
	}
	out := make([]T, 0, n)
	for i, st := range strata {
		pool := make([]T, len(st.recs))
		copy(pool, st.recs)
		rng.Shuffle(len(pool), func(a, b int) { pool[a], pool[b] = pool[b], pool[a] })
		take := quotas[i]
		if take > len(pool) {
			take = len(pool)
		}
		out = append(out, pool[:take]...)
	}
	rng.Shuffle(len(out), func(a, b int) { out[a], out[b] = out[b], out[a] })
	return out
}
