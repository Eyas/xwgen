package internal

import (
	"context"
	"fmt"
	"math/rand/v2"

	"github.com/Eyas/xwgen/pkg/primitives"
)

// MaxLineLength is the maximum supported grid/line dimension, bounded by the
// 64-bit line masks used in the CSP solver.
const MaxLineLength = 64

type AllPossibleLinesParams struct {
	PreferredWords []string
	ObscureWords   []string
	ExcludedWords  []string
	LineLength     int
	MinWordLength  *int
	MaxWordLength  *int
	Rand           *rand.Rand
}

type params struct {
	preferredWords []string
	obscureWords   []string
	excludedWords  []string
	lineLength     int
	minWordLength  int
	maxWordLength  int
	rand           *rand.Rand
}

func asParams(p AllPossibleLinesParams) params {
	pp := params{
		preferredWords: p.PreferredWords,
		obscureWords:   p.ObscureWords,
		excludedWords:  p.ExcludedWords,
		lineLength:     p.LineLength,
		rand:           p.Rand,
	}

	if p.MinWordLength == nil {
		pp.minWordLength = 3
	} else {
		pp.minWordLength = *p.MinWordLength
	}

	if p.MaxWordLength == nil {
		pp.maxWordLength = p.LineLength
	} else {
		pp.maxWordLength = *p.MaxWordLength
	}
	if pp.maxWordLength > p.LineLength {
		pp.maxWordLength = p.LineLength
	}

	return pp
}

// AllPossibleLines returns an unambiguous canonical PossibleLines DAG representing
// every valid crossword line of length p.LineLength matching:
//
//	AnyLine(L) = Words(L)
//	           | BlockBefore(AnyLine(L-1))
//	           | TrailingBlocks(Words(w), L-w)          for w in [minLen, min(maxLen, L-1)]
//	           | BlockBetween(Words(w), AnyLine(L-1-w)) for w in [minLen, min(maxLen, L-1-minLen)]
//
// Every valid line pattern has exactly one derivation, eliminating structural
// duplication (e.g. 43,771 derivations -> 797 unique patterns at N=15).
func AllPossibleLines(ctx context.Context, p AllPossibleLinesParams) (primitives.PossibleLines, error) {
	pp := asParams(p)
	if pp.lineLength > MaxLineLength {
		return primitives.MakeImpossible(0), fmt.Errorf("lineLength %d exceeds maximum %d", pp.lineLength, MaxLineLength)
	}
	if pp.lineLength <= 0 || pp.minWordLength <= 0 || pp.minWordLength > pp.maxWordLength {
		return primitives.MakeImpossible(max(pp.lineLength, 0)), ctx.Err()
	}

	excluded := make(map[string]struct{}, len(pp.excludedWords))
	for _, word := range pp.excludedWords {
		excluded[word] = struct{}{}
	}

	seen := make(map[string]struct{}, len(pp.preferredWords)+len(pp.obscureWords))
	preferredByLen := make([][]string, pp.lineLength+1)
	obscureByLen := make([][]string, pp.lineLength+1)

	for _, word := range pp.preferredWords {
		l := len(word)
		if l < pp.minWordLength || l > pp.maxWordLength {
			continue
		}
		if !isASCIILowerWord(word) {
			continue
		}
		if _, skip := excluded[word]; skip {
			continue
		}
		if _, dup := seen[word]; dup {
			continue
		}
		seen[word] = struct{}{}
		preferredByLen[l] = append(preferredByLen[l], word)
	}

	for _, word := range pp.obscureWords {
		l := len(word)
		if l < pp.minWordLength || l > pp.maxWordLength {
			continue
		}
		if !isASCIILowerWord(word) {
			continue
		}
		if _, skip := excluded[word]; skip {
			continue
		}
		if _, dup := seen[word]; dup {
			continue
		}
		seen[word] = struct{}{}
		obscureByLen[l] = append(obscureByLen[l], word)
	}

	wordsByLen := make([]primitives.PossibleLines, pp.lineLength+1)
	for l := range pp.lineLength + 1 {
		if ctx.Err() != nil {
			return primitives.MakeImpossible(pp.lineLength), ctx.Err()
		}
		if l < pp.minWordLength || l > pp.maxWordLength {
			wordsByLen[l] = primitives.MakeImpossible(l)
			continue
		}
		wordsByLen[l] = primitives.MakeWordsFromPreferredAndObscure(preferredByLen[l], obscureByLen[l], l)
	}

	anyLine := make([]primitives.PossibleLines, pp.lineLength+1)
	for l := range pp.lineLength + 1 {
		if ctx.Err() != nil {
			return primitives.MakeImpossible(pp.lineLength), ctx.Err()
		}
		if l < pp.minWordLength {
			anyLine[l] = primitives.MakeImpossible(l)
			continue
		}

		var parts []primitives.PossibleLines

		// 1. Unbroken word of exact length l.
		if l <= pp.maxWordLength && !isImpossible(wordsByLen[l]) {
			parts = append(parts, wordsByLen[l])
		}

		// 2. Leading block followed by any valid line of length l-1.
		if l-1 >= pp.minWordLength && !isImpossible(anyLine[l-1]) {
			parts = append(parts, primitives.MakeBlockBefore(anyLine[l-1]))
		}

		// 3. Single word of length w followed by (l-w) trailing blocks.
		for w := pp.minWordLength; w <= pp.maxWordLength && w < l; w++ {
			if isImpossible(wordsByLen[w]) {
				continue
			}
			parts = append(parts, primitives.MakeTrailingBlocks(wordsByLen[w], l-w))
		}

		// 4. First word of length w, then a separator block, then any valid line of length l-1-w.
		var betweens []primitives.PossibleLines
		for w := pp.minWordLength; w <= pp.maxWordLength && w <= l-1-pp.minWordLength; w++ {
			rem := l - 1 - w
			if isImpossible(wordsByLen[w]) || isImpossible(anyLine[rem]) {
				continue
			}
			betweens = append(betweens, primitives.MakeBlockBetween(wordsByLen[w], anyLine[rem]))
		}
		if pp.rand != nil && len(betweens) > 1 {
			pp.rand.Shuffle(len(betweens), func(i, j int) {
				betweens[i], betweens[j] = betweens[j], betweens[i]
			})
		}
		parts = append(parts, betweens...)

		anyLine[l] = primitives.MakeCompound(parts, l)
	}

	return anyLine[pp.lineLength], ctx.Err()
}

func isASCIILowerWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func isImpossible(p primitives.PossibleLines) bool {
	_, ok := p.(*primitives.Impossible)
	return ok
}
