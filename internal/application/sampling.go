package application

import (
	"math/rand"
	"sort"
)

// RandomSelect — deterministic random sample: a copy of the slice is
// shuffled by a seeded PRNG and the prefix of min(n, len(recs)) is taken.
// Shared by the HTTP API (GET /versions/{id}/sample) and CLI
// (datahub sample): moved into application so adapters do not duplicate
// the algorithm. The input slice is not modified.
func RandomSelect[T any](recs []T, n int, rng *rand.Rand) []T {
	pool := make([]T, len(recs))
	copy(pool, recs)
	rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if n > len(pool) {
		n = len(pool)
	}
	return pool[:n]
}

// StratifiedSelect — stratified sample by canonical label (labelOf;
// unlabeled records form a separate stratum with key "").
//
// Quotas — largest-remainder method:
// quota_i = floor(n * count_i / total), remainder r_i = (n * count_i) % total;
// missing seats (n - sum(quotas)) go to strata with the largest remainder,
// ties broken by label name (empty label sorts first). Within a stratum
// records are shuffled by the same PRNG; the final slice is shuffled once more.
//
// Behavior with few objects per stratum: the floor(...) quota may be 0;
// the stratum still participates in remainder distribution and may win 1
// seat; take is bounded by stratum size (cannot pick more than exists).
//
// The result is fully deterministic: same input + seed → byte-identical
// slice (input order must be stable).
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
