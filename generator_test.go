package xwgen

import (
	"bufio"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"
)

func loadWords(t testing.TB) []string {
	file, err := os.Open("testdata/words.txt")
	if err != nil {
		t.Fatalf("failed to open words file: %v", err)
	}
	defer file.Close()

	var words []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		words = append(words, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("failed to scan words file: %v", err)
	}
	return words
}

func TestPossibleGrids_5x5(t *testing.T) {
	words := loadWords(t)
	// Use a fixed seed for reproducibility.
	rng := rand.New(rand.NewPCG(42, 1024))

	gen := CreateGenerator(5, words, nil, nil, rng, GeneratorParams{
		MinWordLength: 3,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	count := 0
	maxCount := 5

	fmt.Println("Generated Grids:")
	for grid := range gen.PossibleGrids(ctx) {
		count++
		fmt.Printf("Grid #%d:\n", count)

		// Print the grid representation.
		fmt.Printf("Grid #%d:\n%s\n", count, grid.Repr())

		if count >= maxCount {
			break
		}
	}

	if count != maxCount {
		t.Errorf("expected %d grids, got %d", maxCount, count)
	}
}

func assertValidGrid(t *testing.T, g Grid, dict map[string]bool, minLen, maxLen int) {
	t.Helper()
	n := g.Width()
	if g.Height() != n {
		t.Fatalf("non-square grid %dx%d", g.Width(), g.Height())
	}
	maxBlocks := (n * n * 25) / 100
	blocks := 0
	seenWords := make(map[string]bool)

	for i := range n {
		same := true
		rowBlk, colBlk := 0, 0
		for j := range n {
			rc := g.Get(j, i)
			cc := g.Get(i, j)
			if rc != cc {
				same = false
			}
			if rc == '`' {
				blocks++
				rowBlk++
			}
			if cc == '`' {
				colBlk++
			}
		}
		if same {
			t.Fatalf("row %d is identical to col %d:\n%s", i, i, g.Repr())
		}
		if rowBlk == n || colBlk == n {
			t.Fatalf("all-block line at %d:\n%s", i, g.Repr())
		}
	}
	if blocks > maxBlocks {
		t.Fatalf("too many blocks: %d > %d:\n%s", blocks, maxBlocks, g.Repr())
	}

	checkLine := func(get func(int) rune) {
		var cur []rune
		flush := func() {
			if len(cur) == 0 {
				return
			}
			w := string(cur)
			if len(w) < minLen || len(w) > maxLen {
				t.Fatalf("word %q length out of [%d,%d]:\n%s", w, minLen, maxLen, g.Repr())
			}
			if !dict[w] {
				t.Fatalf("word %q not in dictionary:\n%s", w, g.Repr())
			}
			if seenWords[w] {
				t.Fatalf("duplicate word %q:\n%s", w, g.Repr())
			}
			seenWords[w] = true
			cur = cur[:0]
		}
		for k := range n {
			r := get(k)
			if r == '`' {
				flush()
			} else if r >= 'a' && r <= 'z' {
				cur = append(cur, r)
			} else {
				t.Fatalf("invalid character %q:\n%s", r, g.Repr())
			}
		}
		flush()
	}

	for r := range n {
		checkLine(func(c int) rune { return g.Get(c, r) })
	}
	for c := range n {
		checkLine(func(r int) rune { return g.Get(c, r) })
	}

	// Check 4-connectivity of white squares.
	vis := make([]bool, n*n)
	start := -1
	white := 0
	for r := range n {
		for c := range n {
			if g.Get(c, r) != '`' {
				white++
				if start == -1 {
					start = r*n + c
				}
			}
		}
	}
	q := []int{start}
	vis[start] = true
	reached := 0
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		reached++
		r, c := cur/n, cur%n
		for _, d := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
			nr, nc := r+d[0], c+d[1]
			if nr >= 0 && nr < n && nc >= 0 && nc < n {
				ni := nr*n + nc
				if !vis[ni] && g.Get(nc, nr) != '`' {
					vis[ni] = true
					q = append(q, ni)
				}
			}
		}
	}
	if reached != white {
		t.Fatalf("disconnected white squares (%d/%d reached):\n%s", reached, white, g.Repr())
	}
}

func TestGenerator_GridValidityInvariants(t *testing.T) {
	words := loadWords(t)
	dict := make(map[string]bool, len(words))
	for _, w := range words {
		dict[w] = true
	}

	for _, side := range []int{5, 6, 7, 8} {
		t.Run(fmt.Sprintf("%dx%d", side, side), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(42, uint64(side*100)))
			gen := CreateGenerator(side, words, nil, nil, rng, GeneratorParams{
				MinWordLength: 3,
				MaxWordLength: side,
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			count := 0
			for grid := range gen.PossibleGrids(ctx) {
				assertValidGrid(t, grid, dict, 3, side)
				count++
				if count >= 5 {
					break
				}
			}
			if count != 5 {
				t.Fatalf("expected 5 grids for %dx%d, got %d", side, side, count)
			}
		})
	}
}

func TestGenerator_MinMaxWordLengthRespected(t *testing.T) {
	words := loadWords(t)
	dict := make(map[string]bool, len(words))
	for _, w := range words {
		dict[w] = true
	}

	t.Run("MaxWordLength6_on_8x8", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(42, 1024))
		gen := CreateGenerator(8, words, nil, nil, rng, GeneratorParams{
			MinWordLength: 3,
			MaxWordLength: 6,
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		got := 0
		for grid := range gen.PossibleGrids(ctx) {
			assertValidGrid(t, grid, dict, 3, 6)
			got++
			if got >= 3 {
				break
			}
		}
		if got != 3 {
			t.Fatalf("expected 3 grids with MaxWordLength=6 on 8x8, got %d", got)
		}
	})

	t.Run("MinWordLength4_on_5x5", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(42, 1024))
		gen := CreateGenerator(5, words, nil, nil, rng, GeneratorParams{
			MinWordLength: 4,
			MaxWordLength: 5,
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		got := 0
		for grid := range gen.PossibleGrids(ctx) {
			assertValidGrid(t, grid, dict, 4, 5)
			got++
			if got >= 3 {
				break
			}
		}
		if got != 3 {
			t.Fatalf("expected 3 grids with MinWordLength=4 on 5x5, got %d", got)
		}
	})

	t.Run("MaxWordLength4_on_5x5_UNSAT", func(t *testing.T) {
		// On 5x5 with minLen=3, maxLen=4, and <=25% (6) blocks, no valid layout exists.
		rng := rand.New(rand.NewPCG(42, 1024))
		gen := CreateGenerator(5, words, nil, nil, rng, GeneratorParams{
			MinWordLength: 3,
			MaxWordLength: 4,
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		for grid := range gen.PossibleGrids(ctx) {
			t.Fatalf("expected 0 grids for unsatisfiable 5x5 maxLen=4, got:\n%s", grid.Repr())
		}
	})
}

func TestGenerator_DeterministicWithFixedSeed(t *testing.T) {
	words := loadWords(t)
	run := func() string {
		rng := rand.New(rand.NewPCG(42, 1024))
		gen := CreateGenerator(8, words, nil, nil, rng, GeneratorParams{
			MinWordLength: 3,
			MaxWordLength: 8,
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for grid := range gen.PossibleGrids(ctx) {
			return grid.Repr()
		}
		t.Fatal("failed to generate 8x8 grid")
		return ""
	}
	first := run()
	for i := range 3 {
		if got := run(); got != first {
			t.Fatalf("non-deterministic output on run %d:\nfirst:\n%s\ngot:\n%s", i, first, got)
		}
	}
}

func TestGenerator_ExhaustiveSmallCompleteness(t *testing.T) {
	// 6 distinct words forming exactly 2 valid 3x3 word squares (grid and its transpose):
	//   b a r        b o w
	//   o n e   and  a n e
	//   w e d        r e d
	words := []string{"bar", "one", "wed", "bow", "ane", "red"}
	dict := make(map[string]bool, len(words))
	for _, w := range words {
		dict[w] = true
	}
	rng := rand.New(rand.NewPCG(7, 9))
	gen := CreateGenerator(3, words, nil, nil, rng, GeneratorParams{MinWordLength: 3})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var grids []string
	for g := range gen.PossibleGrids(ctx) {
		assertValidGrid(t, g, dict, 3, 3)
		grids = append(grids, g.Repr())
	}
	// Exactly 2 valid grids: the grid and its transpose.
	if len(grids) != 2 {
		t.Fatalf("expected exactly 2 exhaustive 3x3 grids, got %d: %v", len(grids), grids)
	}
}

func TestGenerator_Forbid2x2Blocks(t *testing.T) {
	words := loadWords(t)
	dict := make(map[string]bool, len(words))
	for _, w := range words {
		dict[w] = true
	}

	for _, side := range []int{5, 7, 8} {
		t.Run(fmt.Sprintf("%dx%d", side, side), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(42, uint64(side*10)))
			gen := CreateGenerator(side, words, nil, nil, rng, GeneratorParams{
				MinWordLength:   3,
				MaxWordLength:   side,
				Forbid2x2Blocks: true,
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			got := 0
			for g := range gen.PossibleGrids(ctx) {
				assertValidGrid(t, g, dict, 3, side)
				for r := range side - 1 {
					for c := range side - 1 {
						if g.Get(c, r) == '`' && g.Get(c+1, r) == '`' &&
							g.Get(c, r+1) == '`' && g.Get(c+1, r+1) == '`' {
							t.Fatalf("found forbidden 2x2 block cluster at (%d,%d):\n%s", r, c, g.Repr())
						}
					}
				}
				got++
				if got >= 3 {
					break
				}
			}
			if got != 3 {
				t.Fatalf("expected 3 grids for %dx%d with Forbid2x2Blocks, got %d", side, side, got)
			}
		})
	}
}

func TestGenerator_ReuseAcrossCalls(t *testing.T) {
	words := loadWords(t)
	dict := make(map[string]bool, len(words))
	for _, w := range words {
		dict[w] = true
	}

	rng := rand.New(rand.NewPCG(42, 1024))
	gen := CreateGenerator(6, words, nil, nil, rng, GeneratorParams{MinWordLength: 3})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for call := range 3 {
		got := 0
		for g := range gen.PossibleGrids(ctx) {
			assertValidGrid(t, g, dict, 3, 6)
			got++
			if got >= 2 {
				break
			}
		}
		if got != 2 {
			t.Fatalf("call %d: expected 2 grids, got %d", call, got)
		}
	}
}

func BenchmarkPossibleGrids(b *testing.B) {
	words := loadWords(b)
	b.ReportAllocs()

	for _, tc := range []struct {
		name              string
		sideLength        int
		numBoardsToReturn int
	}{
		{name: "5x5", sideLength: 5, numBoardsToReturn: 5},
		{name: "6x6", sideLength: 6, numBoardsToReturn: 5},
		{name: "7x7", sideLength: 7, numBoardsToReturn: 5},
		{name: "8x8", sideLength: 8, numBoardsToReturn: 5},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rng := rand.New(rand.NewPCG(42, 1024))
			for b.Loop() {
				gen := CreateGenerator(tc.sideLength, words, nil, nil, rng, GeneratorParams{
					MinWordLength: 3,
				})

				numReturned := 0
				for range gen.PossibleGrids(b.Context()) {
					numReturned++
					if numReturned >= tc.numBoardsToReturn {
						break
					}
				}
				b.ReportMetric(float64(numReturned), "boards_returned")
			}
		})
	}
}
