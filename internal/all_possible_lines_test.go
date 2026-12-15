package internal

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestAllPossibleLines_CanonicalZeroDuplicates(t *testing.T) {
	words := []string{
		"cat", "dog",
		"card", "dart",
		"apple", "berry",
		"planet",
		"orchard",
	}

	for n := 3; n <= 7; n++ {
		pl, err := AllPossibleLines(context.Background(), AllPossibleLinesParams{
			LineLength:     n,
			PreferredWords: words,
			Rand:           rand.New(rand.NewPCG(42, 1024)),
		})
		if err != nil {
			t.Fatalf("N=%d: unexpected error: %v", n, err)
		}

		seen := make(map[string]int)
		var count int64
		for cl := range pl.Iterate() {
			s := string(cl.Line)
			seen[s]++
			count++
		}
		for s, c := range seen {
			if c > 1 {
				t.Errorf("N=%d: duplicate derivation for line %q (%d times)", n, s, c)
			}
		}
		if count != pl.MaxPossibilities() {
			t.Errorf("N=%d: MaxPossibilities() = %d, actual unique lines = %d", n, pl.MaxPossibilities(), count)
		}
	}
}

func TestAllPossibleLines_ExactPatternCountAt15(t *testing.T) {
	// One dummy word per length 3..15 so MaxPossibilities equals the exact number of unique block patterns.
	words := make([]string, 0, 13)
	for l := 3; l <= 15; l++ {
		words = append(words, strings.Repeat("a", l))
	}
	pl, err := AllPossibleLines(context.Background(), AllPossibleLinesParams{
		LineLength:     15,
		PreferredWords: words,
		Rand:           rand.New(rand.NewPCG(1, 2)),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Exact number of valid block patterns of length 15 with min word length 3 is 797
	// (previously 43,771 duplicate derivations in the ambiguous grammar).
	if got := pl.MaxPossibilities(); got != 797 {
		t.Fatalf("N=15 unique pattern count = %d, want 797", got)
	}
}

func TestAllPossibleLines_MinMaxWordLengthAndDedup(t *testing.T) {
	minL, maxL := 4, 5
	pl, err := AllPossibleLines(context.Background(), AllPossibleLinesParams{
		LineLength:     6,
		PreferredWords: []string{"cat", "card", "card", "apple", "planet"},
		ObscureWords:   []string{"card", "berry"},
		ExcludedWords:  []string{"berry"},
		MinWordLength:  &minL,
		MaxWordLength:  &maxL,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for cl := range pl.Iterate() {
		for _, w := range cl.Words {
			if len(w) < minL || len(w) > maxL {
				t.Errorf("word %q violates [%d, %d]", w, minL, maxL)
			}
			if w == "berry" {
				t.Errorf("excluded word %q appeared in line %q", w, string(cl.Line))
			}
		}
	}
	// Length 6 with minLen=4, maxLen=5 and words {"card", "apple"}:
	// "card``", "`card`", "``card", "apple`", "`apple" = 5 unique lines.
	if pl.MaxPossibilities() != 5 {
		t.Fatalf("MaxPossibilities() = %d, want 5", pl.MaxPossibilities())
	}
}

func TestAllPossibleLines_RejectsLineLengthAboveMax(t *testing.T) {
	for _, n := range []int{MaxLineLength + 1, 200} {
		pl, err := AllPossibleLines(context.Background(), AllPossibleLinesParams{
			LineLength:     n,
			PreferredWords: []string{"cat", "dog"},
		})
		if err == nil {
			t.Errorf("N=%d: expected error for lineLength > %d, got nil", n, MaxLineLength)
		}
		if pl.MaxPossibilities() != 0 {
			t.Errorf("N=%d: expected 0 possibilities, got %d", n, pl.MaxPossibilities())
		}
	}
}

func TestAllPossibleLines_FiltersNonASCIILowerWords(t *testing.T) {
	minL, maxL := 3, 4
	pl, err := AllPossibleLines(context.Background(), AllPossibleLinesParams{
		LineLength:     4,
		PreferredWords: []string{"éé", "000", "CAT", "a-b", "i\u0307a", "cat"},
		ObscureWords:   []string{"ññ", "1234", "DOG", "dog"},
		MinWordLength:  &minL,
		MaxWordLength:  &maxL,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Only "cat" and "dog" (length 3) are valid -> "cat`", "`cat", "dog`", "`dog" = 4 lines.
	if got := pl.MaxPossibilities(); got != 4 {
		t.Fatalf("MaxPossibilities() = %d, want 4", got)
	}
	for cl := range pl.Iterate() {
		for _, w := range cl.Words {
			if w != "cat" && w != "dog" {
				t.Errorf("unexpected word %q in line %q", w, string(cl.Line))
			}
		}
	}
}
