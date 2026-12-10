package integration

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestSplitIsScopedToDataset(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	if _, _, err := application.LoadSplitGroups(ctx, pool, ""); err == nil {
		t.Fatal("empty database accepted")
	}

	a := newDataset(t, "a")
	seed := makeRecord(t, "v1", "same", "shared", "train", "example")
	for i := 1; i <= 2; i++ {
		key := fmt.Sprintf("v%d", i)
		v := newVersion(t, a, key, i)
		rows := []domain.RecordInput{seed, makeRecord(t, key, "other", key, "train", key)}
		if _, err := bulkUpsert(t, pool, a, v, rows); err != nil {
			t.Fatal(err)
		}
	}
	split := func(key string, want map[string]int) application.SplitAssignment {
		t.Helper()
		keys, counts, err := application.LoadSplitGroups(ctx, pool, key)
		if err != nil || !maps.Equal(counts, want) {
			t.Fatalf("dataset %q: counts=%v, error=%v, want %v", key, counts, err, want)
		}
		return application.AssignSplits(keys, counts, 42)
	}
	wantA := map[string]int{"shared": 2, "v1": 1, "v2": 1}
	before := split("", wantA)

	b := newDataset(t, "b")
	v := newVersion(t, b, "v1", 1)
	if _, err := bulkUpsert(t, pool, b, v, []domain.RecordInput{seed, makeRecord(t, "v1", "other", "only-b", "test", "b")}); err != nil {
		t.Fatal(err)
	}
	if after := split("a", wantA); !maps.Equal(before, after) {
		t.Fatalf("dataset a changed after importing b: %v -> %v", before, after)
	}
	split("b", map[string]int{"shared": 1, "only-b": 1})
	if _, _, err := application.LoadSplitGroups(ctx, pool, ""); err == nil || !strings.Contains(err.Error(), "--dataset") {
		t.Fatalf("ambiguous default: %v", err)
	}
	if _, _, err := application.LoadSplitGroups(ctx, pool, "missing"); err == nil {
		t.Fatal("unknown dataset accepted")
	}
}
