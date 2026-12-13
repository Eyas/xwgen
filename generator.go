package xwgen

import (
	"context"
	"iter"
	"math/rand/v2"

	"github.com/Eyas/xwgen/internal/engine"
)

// Direction is an enum representing the direction of a line in a grid, either 'Horizontal' or 'Vertical'.
type Direction int

const (
	DirectionHorizontal Direction = iota
	DirectionVertical
)

type Generator struct {
	LineLength      int
	PreferredWords  []string
	ObscureWords    []string
	ExcludedWords   []string
	MinWordLength   *int
	MaxWordLength   *int
	Forbid2x2Blocks bool

	rand *rand.Rand

	// Do not access this field directly; use the engine method instead.
	lazyEngine *engine.SlabEngine
}

type GeneratorParams struct {
	MinWordLength   int
	MaxWordLength   int
	Forbid2x2Blocks bool
}

func CreateGenerator(lineLength int, preferredWords, obscureWords, excludedWords []string, rng *rand.Rand, params GeneratorParams) *Generator {
	var minWordLength, maxWordLength *int
	if params.MinWordLength > 0 {
		minWordLength = &params.MinWordLength
	}
	if params.MaxWordLength > 0 {
		maxWordLength = &params.MaxWordLength
	}
	if rng == nil {
		rng = rand.New(rand.NewPCG(0, 0))
	}
	return &Generator{
		LineLength:      lineLength,
		PreferredWords:  preferredWords,
		ObscureWords:    obscureWords,
		ExcludedWords:   excludedWords,
		MinWordLength:   minWordLength,
		MaxWordLength:   maxWordLength,
		Forbid2x2Blocks: params.Forbid2x2Blocks,
		rand:            rng,
	}
}

func (g *Generator) engine() *engine.SlabEngine {
	if g.lazyEngine != nil {
		return g.lazyEngine
	}
	minLen := 3
	if g.MinWordLength != nil && *g.MinWordLength > 0 {
		minLen = *g.MinWordLength
	}
	maxLen := g.LineLength
	if g.MaxWordLength != nil && *g.MaxWordLength > 0 && *g.MaxWordLength < maxLen {
		maxLen = *g.MaxWordLength
	}

	idx := engine.NewWordIndex(g.PreferredWords, g.ObscureWords, g.ExcludedWords, minLen, maxLen)
	g.lazyEngine = engine.NewSlabEngine(idx, engine.Config{
		SideLength:      g.LineLength,
		MinWordLen:      minLen,
		MaxWordLen:      maxLen,
		Forbid2x2Blocks: g.Forbid2x2Blocks,
	})
	return g.lazyEngine
}

// PossibleGrids yields unique valid crossword grids using the zero-allocation
// Level-Stamped Bump-Slab O(N^2) Segment-DAG joint solver.
func (g *Generator) PossibleGrids(ctx context.Context) iter.Seq[Grid] {
	return func(yield func(Grid) bool) {
		if g.LineLength <= 0 || g.LineLength > engine.MaxGridSize {
			return
		}
		if ctx.Err() != nil {
			return
		}

		rng := g.rand
		if rng == nil {
			rng = rand.New(rand.NewPCG(0, 0))
		}

		eng := g.engine()
		eng.Solve(ctx, rng, func(rows [][]rune) bool {
			return yield(NewGrid(rows))
		})
	}
}
