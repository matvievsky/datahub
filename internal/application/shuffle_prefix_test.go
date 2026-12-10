package application

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestShufflePrefixMatchesFullShuffle(t *testing.T) {
	for _, tc := range []struct{ population, take int }{
		{0, 0}, {1, 3}, {32, 0}, {32, 4}, {32, 31}, {32, 32},
		{inMemoryShuffleLimit, 1}, {inMemoryShuffleLimit + 1, 0},
		{inMemoryShuffleLimit + 1, 1}, {inMemoryShuffleLimit + 2, 73},
		{2*inMemoryShuffleLimit + 25, 1000}, {inMemoryShuffleLimit + 3, inMemoryShuffleLimit + 3},
	} {
		for _, seed := range []int64{0, 42, -7} {
			t.Run(fmt.Sprintf("%d_%d_seed%d", tc.population, tc.take, seed), func(t *testing.T) {
				full := make([]int, tc.population)
				for i := range full {
					full[i] = i
				}
				ref := rand.New(rand.NewSource(seed))
				ref.Shuffle(len(full), func(i, j int) { full[i], full[j] = full[j], full[i] })
				rng := rand.New(rand.NewSource(seed))
				got, err := shufflePrefix(t.Context(), rng, tc.population, tc.take)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, full[:min(tc.take, len(full))]) {
					t.Fatal("prefix differs from full Shuffle")
				}
				if rng.Int63() != ref.Int63() {
					t.Fatal("subsequent RNG draws differ")
				}
			})
		}
	}
}

// Cancelling from the RNG makes the interruption repeatable without timers.
type cancellingShuffleSource struct {
	rand.Source
	draws  int
	cancel context.CancelFunc
}

func (s *cancellingShuffleSource) Int63() int64 {
	s.draws++
	if s.draws == 100 {
		s.cancel()
	}
	return s.Source.Int63()
}

func TestShufflePrefixCancellationRemovesTempFile(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	for _, take := range []int{0, 3, inMemoryShuffleLimit + 5} {
		ctx, cancel := context.WithCancel(t.Context())
		source := &cancellingShuffleSource{Source: rand.NewSource(42), cancel: cancel}
		_, err := shufflePrefix(ctx, rand.New(source), inMemoryShuffleLimit+5, take)
		cancel()
		if !errors.Is(err, context.Canceled) || source.draws >= inMemoryShuffleLimit {
			t.Fatalf("take=%d: %d draws, error %v", take, source.draws, err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("temporary files after cancellation: %v", files)
	}
}

func TestShufflePrefixTempDirectoryUnavailable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, missing)
	}
	rng := rand.New(rand.NewSource(0))
	if _, err := shufflePrefix(t.Context(), rng, inMemoryShuffleLimit+1, 0); err != nil {
		t.Fatalf("empty prefix should not need a file: %v", err)
	}
	if _, err := shufflePrefix(t.Context(), rng, inMemoryShuffleLimit+1, 1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want file creation error, got %v", err)
	}
}
