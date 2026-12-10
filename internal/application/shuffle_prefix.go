package application

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"slices"
)

const (
	inMemoryShuffleLimit = 64 * 1024
	shuffleBlockSize     = 4096 // swap indices per block
)

// shufflePrefix returns the original positions of the first take items in a
// full rng.Shuffle. Even an empty prefix consumes all the shuffle's RNG draws.
func shufflePrefix(ctx context.Context, rng *rand.Rand, population, take int) ([]int, error) {
	if population < 0 || take < 0 {
		return nil, fmt.Errorf("negative shuffle size: population=%d, take=%d", population, take)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	take = min(take, population)
	if take == 0 {
		return []int{}, visitShuffle(ctx, rng, population, func(int, int) error { return nil })
	}
	// A dense permutation also fits O(take) when most positions are requested.
	if population <= inMemoryShuffleLimit || take >= population-take {
		positions := make([]int, population)
		for i := range positions {
			if i%shuffleBlockSize == 0 && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			positions[i] = i
		}
		if err := visitShuffle(ctx, rng, population, func(i, j int) error {
			positions[i], positions[j] = positions[j], positions[i]
			return nil
		}); err != nil {
			return nil, err
		}
		if take < population-take {
			return slices.Clone(positions[:take]), nil
		}
		return positions[:take], nil
	}
	return readShufflePrefix(ctx, rng, population, take)
}

// Rand.Shuffle takes a callback with no error return. Stop its loop immediately
// on cancellation or failed I/O, allowing unrelated panics to propagate.
func visitShuffle(ctx context.Context, rng *rand.Rand, population int, visit func(int, int) error) (err error) {
	type stop struct{ err error }
	defer func() {
		if p := recover(); p != nil {
			if failure, ok := p.(stop); ok {
				err = failure.err
			} else {
				panic(p)
			}
		}
	}()
	rng.Shuffle(population, func(i, j int) {
		if i%shuffleBlockSize == 0 && ctx.Err() != nil {
			panic(stop{ctx.Err()})
		}
		if err := visit(i, j); err != nil {
			panic(stop{err})
		}
	})
	return ctx.Err()
}

func readShufflePrefix(ctx context.Context, rng *rand.Rand, population, take int) (prefix []int, err error) {
	file, err := os.CreateTemp("", "datahub-shuffle-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, file.Close(), os.Remove(file.Name()))
		if err != nil {
			prefix = nil
		}
	}()

	// Shuffle visits i in descending order, so only its partner j goes to disk.
	var block [shuffleBlockSize * 8]byte
	used := 0
	err = visitShuffle(ctx, rng, population, func(_, j int) error {
		binary.LittleEndian.PutUint64(block[used:], uint64(j))
		used += 8
		if used == len(block) {
			used = 0
			_, err := file.Write(block[:])
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(block[:used]); err != nil {
		return nil, err
	}

	// Undo swaps in reverse order. A tracked position holds the output slot
	// that will need the item originally at that position.
	prefix = make([]int, take)
	slots := make(map[int]int, take)
	for i := range take {
		if i%shuffleBlockSize == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slots[i] = i
		prefix[i] = i
	}
	i := 1
	for remaining := population - 1; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count := min(remaining, shuffleBlockSize)
		remaining -= count
		if _, err := file.ReadAt(block[:count*8], int64(remaining)*8); err != nil {
			return nil, err
		}
		for k := count - 1; k >= 0; k-- {
			j := int(binary.LittleEndian.Uint64(block[k*8:]))
			left, hasLeft := slots[i]
			right, hasRight := slots[j]
			if hasLeft || hasRight {
				delete(slots, i)
				delete(slots, j)
				if hasLeft {
					slots[j] = left
					prefix[left] = j
				}
				if hasRight {
					slots[i] = right
					prefix[right] = i
				}
			}
			i++
		}
	}
	return prefix, ctx.Err()
}
