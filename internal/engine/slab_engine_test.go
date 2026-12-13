package engine

import (
	"bufio"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyas/xwgen/internal"
)

func loadTestWords(t testing.TB) []string {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "words.txt")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("failed to open %s: %v", path, err)
	}
	defer f.Close()

	var words []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if w := strings.TrimSpace(sc.Text()); w != "" {
			words = append(words, w)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return words
}

func TestDAGSchema_ExactCanonicalPatternCount(t *testing.T) {
	// With exactly 1 word per length 3..15, ExactPatternCount() equals the exact
	// number of canonical block patterns for a line of length N.
	var onePerLen []string
	for l := 3; l <= 15; l++ {
		onePerLen = append(onePerLen, strings.Repeat("a", l))
	}

	// Verify exact match against canonical internal.AllPossibleLines for N = 3..15
	// and assert the well-known canonical count of 797 at N = 15.
	for n := 3; n <= 15; n++ {
		idx := NewWordIndex(onePerLen, nil, nil, 3, n)
		eng := NewSlabEngine(idx, Config{
			SideLength: n,
			MinWordLen: 3,
			MaxWordLen: n,
		})
		got := eng.ExactPatternCount()

		pl, err := internal.AllPossibleLines(t.Context(), internal.AllPossibleLinesParams{
			PreferredWords: onePerLen,
			LineLength:     n,
		})
		if err != nil {
			t.Fatalf("N=%d: AllPossibleLines error: %v", n, err)
		}
		want := pl.MaxPossibilities()
		if got != want {
			t.Fatalf("N=%d: ExactPatternCount()=%d, want %d (matching internal.AllPossibleLines)", n, got, want)
		}
		if n == 15 && got != 797 {
			t.Fatalf("N=15: ExactPatternCount()=%d, want 797", got)
		}
	}
}

func TestWordIndex_DedupExclusionsAndPosLetters(t *testing.T) {
	pref := []string{"cat", "dog", "bad!", "ab", "toolong", "cat"}
	obsc := []string{"dog", "fox", "bat"}
	excl := []string{"fox"}

	idx := NewWordIndex(pref, obsc, excl, 3, 5)
	b := &idx.Buckets[3]
	if b.Count != 3 {
		t.Fatalf("expected 3 unique valid 3-letter words, got %d (%v)", b.Count, b.Words)
	}
	if b.NumPref != 2 {
		t.Fatalf("expected 2 preferred words (cat, dog), got %d (%v)", b.NumPref, b.Words)
	}
	// Preferred words must come before obscure words.
	if !slices.Equal(b.Words, []string{"cat", "dog", "bat"}) {
		t.Fatalf("unexpected word order: %v", b.Words)
	}
	// Verify PosLetters[0] has {b, c, d}.
	wantPos0 := LetterBit('b'-'a') | LetterBit('c'-'a') | LetterBit('d'-'a')
	if b.PosLetters[0] != wantPos0 {
		t.Fatalf("PosLetters[0]=%#x, want %#x", b.PosLetters[0], wantPos0)
	}
}

func TestSlabEngine_ZeroPerSolveSearchAllocations(t *testing.T) {
	words := loadTestWords(t)
	idx := NewWordIndex(words, nil, nil, 3, 7)
	eng := NewSlabEngine(idx, Config{
		SideLength: 7,
		MinWordLen: 3,
		MaxWordLen: 7,
	})

	ctx := t.Context()
	// Warm up the bump-slab arena and trail capacities once.
	rng := rand.New(rand.NewPCG(42, 1024))
	warmed := false
	eng.Solve(ctx, rng, func(rows [][]rune) bool {
		warmed = true
		return false
	})
	if !warmed {
		t.Fatal("warmup Solve returned no grid")
	}

	// Subsequent solves on the same SlabEngine reuse the bump-slab and trails,
	// allocating only the single yielded grid ([]rune rows) and dedup key.
	allocs := testing.AllocsPerRun(5, func() {
		localRng := rand.New(rand.NewPCG(42, 1024))
		got := false
		eng.Solve(ctx, localRng, func(rows [][]rune) bool {
			got = true
			return false
		})
		if !got {
			t.Fatal("Solve returned no grid")
		}
	})
	// 7 rows + 1 outer slice + 1 dedup buf + 1 key string = ~10 allocs, completely
	// independent of search tree size.
	if allocs > 25 {
		t.Fatalf("expected near-zero per-solve allocations after warmup (<=25), got %.1f allocs/run", allocs)
	}
}

func TestSlabEngine_BacktrackChunkUndoIntegrity(t *testing.T) {
	// Tight 3x3 word-square dictionary with extra decoy words that trigger heavy
	// removeWordFromOtherLines + 1-chunk undo unwinding across backtracks.
	words := []string{
		"bar", "one", "wed", "bow", "ane", "red",
		"bat", "oar", "art", "rat", "tar", "tan",
		"ant", "net", "ten", "ban", "nab", "bet",
	}
	idx := NewWordIndex(words, nil, nil, 3, 3)

	collectAll := func(eng *SlabEngine, seed uint64) []string {
		rng := rand.New(rand.NewPCG(seed, seed*31+7))
		var out []string
		eng.Solve(t.Context(), rng, func(rows [][]rune) bool {
			var sb strings.Builder
			for _, r := range rows {
				sb.WriteString(string(r))
				sb.WriteByte('\n')
			}
			out = append(out, sb.String())
			return true
		})
		slices.Sort(out)
		return out
	}

	eng1 := NewSlabEngine(idx, Config{SideLength: 3, MinWordLen: 3, MaxWordLen: 3})
	solsFresh := collectAll(eng1, 1)
	if len(solsFresh) < 2 {
		t.Fatalf("expected at least 2 valid 3x3 grids, got %d", len(solsFresh))
	}

	// Re-solving on the same engine with different seeds must exhaustively find the
	// exact same solution set (verifying chunkTrail + slotTrail + slabTop restoration).
	for _, seed := range []uint64{2, 3, 4} {
		solsReuse := collectAll(eng1, seed)
		if !slices.Equal(solsFresh, solsReuse) {
			t.Fatalf("seed %d mismatch: fresh=%d grids, reused=%d grids", seed, len(solsFresh), len(solsReuse))
		}
	}
}

func TestSlabEngine_Forbid2x2Blocks(t *testing.T) {
	words := loadTestWords(t)
	for _, side := range []int{5, 6, 7, 8} {
		idx := NewWordIndex(words, nil, nil, 3, side)
		eng := NewSlabEngine(idx, Config{
			SideLength:      side,
			MinWordLen:      3,
			MaxWordLen:      side,
			Forbid2x2Blocks: true,
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		rng := rand.New(rand.NewPCG(42, uint64(side*100)))
		got := 0
		eng.Solve(ctx, rng, func(rows [][]rune) bool {
			for r := range side - 1 {
				for c := range side - 1 {
					if rows[r][c] == BlockedRune && rows[r][c+1] == BlockedRune &&
						rows[r+1][c] == BlockedRune && rows[r+1][c+1] == BlockedRune {
						t.Fatalf("side=%d: found forbidden 2x2 block cluster at (%d,%d)", side, r, c)
					}
				}
			}
			got++
			return got < 3
		})
		cancel()
		if got != 3 {
			t.Fatalf("side=%d: expected 3 grids with Forbid2x2Blocks, got %d", side, got)
		}
	}
}
