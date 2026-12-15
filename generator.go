package xwgen

import (
	"context"
	"iter"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"

	"github.com/Eyas/xwgen/internal"
	"github.com/Eyas/xwgen/pkg/primitives"
)

const (
	// MaxLineLength is the maximum supported grid/line dimension, bounded by the
	// 64-bit line masks used in the CSP solver.
	MaxLineLength    = internal.MaxLineLength
	kBlockedRune     = '`'
	maxBlockPercent  = 25
	lubyRestartBase  = 48
	lcvPrefWeight    = 5.0
	lcvBlockPenalty  = 2.5
	lcvJitter        = 0.5
	wdegFocusFactor  = 0.45
	sharedBlockBoost = 2.8
	singleBlockBoost = 0.5
	budgetBrakePen   = 3.0
)

// Direction is an enum representing the direction of a line in a grid, either 'Horizontal' or 'Vertical'.
type Direction int

const (
	DirectionHorizontal Direction = iota
	DirectionVertical
)

type Generator struct {
	LineLength     int
	PreferredWords []string
	ObscureWords   []string
	ExcludedWords  []string
	MinWordLength  *int
	MaxWordLength  *int

	rand *rand.Rand

	// Do not access this field directly, use the allPossibleLines method instead.
	lazyAllPossibleLines primitives.PossibleLines
}

type GeneratorParams struct {
	MinWordLength int
	MaxWordLength int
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
		LineLength:     lineLength,
		PreferredWords: preferredWords,
		ObscureWords:   obscureWords,
		ExcludedWords:  excludedWords,
		MinWordLength:  minWordLength,
		MaxWordLength:  maxWordLength,
		rand:           rng,
	}
}

func (g *Generator) allPossibleLines(ctx context.Context) (primitives.PossibleLines, error) {
	var err error
	if g.lazyAllPossibleLines == nil {
		g.lazyAllPossibleLines, err = internal.AllPossibleLines(ctx, internal.AllPossibleLinesParams{
			LineLength:     g.LineLength,
			PreferredWords: g.PreferredWords,
			ObscureWords:   g.ObscureWords,
			ExcludedWords:  g.ExcludedWords,
			MinWordLength:  g.MinWordLength,
			MaxWordLength:  g.MaxWordLength,
			Rand:           g.rand,
		})
	}
	return g.lazyAllPossibleLines, err
}

func (g *Generator) PossibleGrids(ctx context.Context) iter.Seq[Grid] {
	return func(yield func(Grid) bool) {
		n := g.LineLength
		if n <= 0 || n > MaxLineLength {
			return
		}
		apl, err := g.allPossibleLines(ctx)
		if err != nil || apl.MaxPossibilities() == 0 {
			return
		}

		rng := g.rand
		if rng == nil {
			rng = rand.New(rand.NewPCG(0, 0))
		}

		minWordLen := 3
		if g.MinWordLength != nil && *g.MinWordLength > 0 {
			minWordLen = *g.MinWordLength
		}

		runner := &cspRunner{
			n:          n,
			minWordLen: minWordLen,
			maxBlocks:  (n * n * maxBlockPercent) / 100,
			rng:        rng,
			rowW:       make([]float64, n),
			colW:       make([]float64, n),
			seen:       make(map[string]struct{}),
		}
		for i := range n {
			runner.rowW[i] = 1.0
			runner.colW[i] = 1.0
		}

		root := &cspState{
			n:      n,
			across: make([]primitives.PossibleLines, n),
			down:   make([]primitives.PossibleLines, n),
			cells:  make([]primitives.CharSet, n*n),
		}
		full := primitives.FullCharSet()
		for i := range n {
			root.across[i] = apl
			root.down[i] = apl
		}
		for i := range n * n {
			root.cells[i] = full
		}

		allDirty := fullLineMask(n)
		if !runner.propagate(ctx, root, allDirty, allDirty) {
			return
		}

		// Luby restarts with persistent dom/wdeg weights eliminate heavy-tailed dead ends
		// while preserving exact completeness (a finite search space terminates once the
		// unbounded Luby budget exceeds its total conflicts).
		attempt := 0
		for ctx.Err() == nil && !runner.stoppedByCaller {
			attempt++
			runner.restartConflicts = 0
			runner.conflictLimit = int64(lubyRestartBase * luby(attempt))
			runner.hitRestartLimit = false

			runner.search(ctx, root.clone(), yield)
			if runner.stoppedByCaller || ctx.Err() != nil {
				return
			}
			if !runner.hitRestartLimit {
				return
			}
		}
	}
}

type usedWordEntry struct {
	word string
	dir  Direction
	idx  int
}

type cspState struct {
	n      int
	across []primitives.PossibleLines
	down   []primitives.PossibleLines
	cells  []primitives.CharSet
	used   []usedWordEntry
}

func (s *cspState) clone() *cspState {
	c := &cspState{
		n:      s.n,
		across: make([]primitives.PossibleLines, s.n),
		down:   make([]primitives.PossibleLines, s.n),
		cells:  make([]primitives.CharSet, s.n*s.n),
	}
	copy(c.across, s.across)
	copy(c.down, s.down)
	copy(c.cells, s.cells)
	if len(s.used) > 0 {
		c.used = make([]usedWordEntry, len(s.used))
		copy(c.used, s.used)
	}
	return c
}

type cspRunner struct {
	n          int
	minWordLen int
	maxBlocks  int
	rng        *rand.Rand

	rowW []float64
	colW []float64

	seen            map[string]struct{}
	stoppedByCaller bool

	restartConflicts int64
	conflictLimit    int64
	hitRestartLimit  bool

	rowCnt   [27]int64
	rowPref  [27]int64
	colCnt   [27]int64
	colPref  [27]int64
	colCells [64]primitives.CharSet
}

func luby(i int) int {
	k := 1
	for (1<<k)-1 < i {
		k++
	}
	if i == (1<<k)-1 {
		return 1 << (k - 1)
	}
	return luby(i - (1 << (k - 1)) + 1)
}

func fullLineMask(n int) uint64 {
	if n >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << uint(n)) - 1
}

// propagate enforces worklist AC-3 to fixpoint, including definite-word uniqueness,
// block-budget pruning via FilterMaxBlocks, line-equality checks, and 4-connectivity.
func (r *cspRunner) propagate(ctx context.Context, st *cspState, dirtyAcross, dirtyDown uint64) bool {
	n := r.n
	if ctx.Err() != nil {
		return false
	}

	var filterAcrossMask, filterDownMask uint64
	var needFilterAcrossBuf, needFilterDownBuf [64]uint64
	var needFilterAcross, needFilterDown []uint64
	var colCells []primitives.CharSet
	if n <= len(needFilterAcrossBuf) {
		needFilterAcross = needFilterAcrossBuf[:n]
		needFilterDown = needFilterDownBuf[:n]
		colCells = r.colCells[:n]
	} else {
		needFilterAcross = make([]uint64, n)
		needFilterDown = make([]uint64, n)
		colCells = make([]primitives.CharSet, n)
	}

	priorDefBlocks := 0
	for _, cs := range st.cells {
		if cs.Bits() == 1 {
			priorDefBlocks++
		}
	}

	propagateDefiniteWords := func(dir Direction, idx int, line primitives.PossibleLines) bool {
		dw := line.DefiniteWords()
		if len(dw) == 0 {
			return true
		}
		// Reject duplicate words within the same line.
		for i := range dw {
			for j := i + 1; j < len(dw); j++ {
				if dw[i] == dw[j] {
					r.bumpWeight(dir, idx)
					return false
				}
			}
		}

		var newlyClaimed []string
		for _, w := range dw {
			ownedBySelf := false
			for _, u := range st.used {
				if u.word == w {
					if u.dir == dir && u.idx == idx {
						ownedBySelf = true
						break
					}
					r.bumpWeight(dir, idx)
					r.bumpWeight(u.dir, u.idx)
					return false
				}
			}
			if !ownedBySelf {
				st.used = append(st.used, usedWordEntry{word: w, dir: dir, idx: idx})
				newlyClaimed = append(newlyClaimed, w)
			}
		}
		if len(newlyClaimed) == 0 {
			return true
		}

		// Exclude newly claimed words from every other line immediately.
		for i := range n {
			if dir != DirectionHorizontal || i != idx {
				old := st.across[i]
				nw := old.RemoveWordOptions(newlyClaimed)
				if nw.MaxPossibilities() == 0 {
					r.rowW[i] += 1.0
					return false
				}
				if nw != old {
					st.across[i] = nw
					dirtyAcross |= uint64(1) << uint(i)
				}
			}
			if dir != DirectionVertical || i != idx {
				old := st.down[i]
				nw := old.RemoveWordOptions(newlyClaimed)
				if nw.MaxPossibilities() == 0 {
					r.colW[i] += 1.0
					return false
				}
				if nw != old {
					st.down[i] = nw
					dirtyDown |= uint64(1) << uint(i)
				}
			}
		}
		return true
	}

	// Check any lines that are already definite at entry.
	for i := range n {
		if st.across[i].MaxPossibilities() == 0 || st.down[i].MaxPossibilities() == 0 {
			return false
		}
		if len(st.across[i].DefiniteWords()) > 0 {
			if !propagateDefiniteWords(DirectionHorizontal, i, st.across[i]) {
				return false
			}
		}
		if len(st.down[i].DefiniteWords()) > 0 {
			if !propagateDefiniteWords(DirectionVertical, i, st.down[i]) {
				return false
			}
		}
	}

	for dirtyAcross != 0 || dirtyDown != 0 || filterAcrossMask != 0 || filterDownMask != 0 {
		if ctx.Err() != nil {
			return false
		}

		// 1. Extract CharSets from dirty rows into cells.
		for dirtyAcross != 0 {
			row := bits.TrailingZeros64(dirtyAcross)
			dirtyAcross &^= uint64(1) << uint(row)

			line := st.across[row]
			if !propagateDefiniteWords(DirectionHorizontal, row, line) {
				return false
			}
			if line.MaxPossibilities() == 1 && st.down[row].MaxPossibilities() == 1 {
				a := line.FirstOrNull()
				d := st.down[row].FirstOrNull()
				if a == nil || d == nil || slices.Equal(a.Line, d.Line) {
					r.rowW[row] += 1.0
					r.colW[row] += 1.0
					return false
				}
			}
			for col := range n {
				idx := row*n + col
				old := st.cells[idx]
				if old.Count() <= 1 {
					continue
				}
				allowed := primitives.CharSetFromBits(^old.Bits())
				line.CharsAt(&allowed, col)
				nw := primitives.CharSetFromBits(old.Bits() & allowed.Bits())
				if nw.IsEmpty() {
					r.rowW[row] += 1.0
					r.colW[col] += 1.0
					return false
				}
				if nw.Bits() != old.Bits() {
					st.cells[idx] = nw
					needFilterDown[col] |= uint64(1) << uint(row)
					filterDownMask |= uint64(1) << uint(col)
				}
			}
		}

		// 2. Extract CharSets from dirty columns into cells.
		for dirtyDown != 0 {
			col := bits.TrailingZeros64(dirtyDown)
			dirtyDown &^= uint64(1) << uint(col)

			line := st.down[col]
			if !propagateDefiniteWords(DirectionVertical, col, line) {
				return false
			}
			if line.MaxPossibilities() == 1 && st.across[col].MaxPossibilities() == 1 {
				a := st.across[col].FirstOrNull()
				d := line.FirstOrNull()
				if a == nil || d == nil || slices.Equal(a.Line, d.Line) {
					r.rowW[col] += 1.0
					r.colW[col] += 1.0
					return false
				}
			}
			for row := range n {
				idx := row*n + col
				old := st.cells[idx]
				if old.Count() <= 1 {
					continue
				}
				allowed := primitives.CharSetFromBits(^old.Bits())
				line.CharsAt(&allowed, row)
				nw := primitives.CharSetFromBits(old.Bits() & allowed.Bits())
				if nw.IsEmpty() {
					r.rowW[row] += 1.0
					r.colW[col] += 1.0
					return false
				}
				if nw.Bits() != old.Bits() {
					st.cells[idx] = nw
					needFilterAcross[row] |= uint64(1) << uint(col)
					filterAcrossMask |= uint64(1) << uint(row)
				}
			}
		}

		// 3. Filter across lines on changed cells.
		for filterAcrossMask != 0 {
			row := bits.TrailingZeros64(filterAcrossMask)
			filterAcrossMask &^= uint64(1) << uint(row)
			cellMask := needFilterAcross[row]
			needFilterAcross[row] = 0

			old := st.across[row]
			var cur primitives.PossibleLines
			if cellMask&(cellMask-1) == 0 {
				col := bits.TrailingZeros64(cellMask)
				cell := &st.cells[row*n+col]
				if ch, single := cell.SingleRune(); single {
					cur = old.Filter(ch, col)
				} else {
					cur = old.FilterAny(cell, col)
				}
				if cur.MaxPossibilities() == 0 {
					r.rowW[row] += 1.0
					r.colW[col] += 1.0
					return false
				}
			} else {
				cur = old.FilterCells(st.cells[row*n:(row+1)*n], cellMask)
				if cur.MaxPossibilities() == 0 {
					r.rowW[row] += 1.0
					share := 1.0 / float64(bits.OnesCount64(cellMask))
					for m := cellMask; m != 0; m &= m - 1 {
						r.colW[bits.TrailingZeros64(m)] += share
					}
					return false
				}
			}
			if cur != old {
				st.across[row] = cur
				dirtyAcross |= uint64(1) << uint(row)
			}
		}

		// 4. Filter down lines on changed cells.
		for filterDownMask != 0 {
			col := bits.TrailingZeros64(filterDownMask)
			filterDownMask &^= uint64(1) << uint(col)
			cellMask := needFilterDown[col]
			needFilterDown[col] = 0

			old := st.down[col]
			var cur primitives.PossibleLines
			if cellMask&(cellMask-1) == 0 {
				row := bits.TrailingZeros64(cellMask)
				cell := &st.cells[row*n+col]
				if ch, single := cell.SingleRune(); single {
					cur = old.Filter(ch, row)
				} else {
					cur = old.FilterAny(cell, row)
				}
				if cur.MaxPossibilities() == 0 {
					r.rowW[row] += 1.0
					r.colW[col] += 1.0
					return false
				}
			} else {
				for m := cellMask; m != 0; m &= m - 1 {
					row := bits.TrailingZeros64(m)
					colCells[row] = st.cells[row*n+col]
				}
				cur = old.FilterCells(colCells, cellMask)
				if cur.MaxPossibilities() == 0 {
					r.colW[col] += 1.0
					share := 1.0 / float64(bits.OnesCount64(cellMask))
					for m := cellMask; m != 0; m &= m - 1 {
						r.rowW[bits.TrailingZeros64(m)] += share
					}
					return false
				}
			}
			if cur != old {
				st.down[col] = cur
				dirtyDown |= uint64(1) << uint(col)
			}
		}

		// 5. Block-budget propagation when AC-3 queue drains.
		if dirtyAcross == 0 && dirtyDown == 0 && filterAcrossMask == 0 && filterDownMask == 0 {
			rowMinSum, colMinSum := 0, 0
			for i := range n {
				rowMinSum += st.across[i].MinBlocks()
				colMinSum += st.down[i].MinBlocks()
			}
			if rowMinSum > r.maxBlocks || colMinSum > r.maxBlocks {
				return false
			}

			// Tighten any line whose max-block cap can prune overly-blocked branches.
			rowSlack := r.maxBlocks - rowMinSum
			colSlack := r.maxBlocks - colMinSum
			for i := range n {
				if rowCap := st.across[i].MinBlocks() + rowSlack; rowCap < n {
					old := st.across[i]
					nw := old.FilterMaxBlocks(rowCap)
					if nw.MaxPossibilities() == 0 {
						r.rowW[i] += 1.0
						return false
					}
					if nw != old {
						st.across[i] = nw
						dirtyAcross |= uint64(1) << uint(i)
					}
				}
				if colCap := st.down[i].MinBlocks() + colSlack; colCap < n {
					old := st.down[i]
					nw := old.FilterMaxBlocks(colCap)
					if nw.MaxPossibilities() == 0 {
						r.colW[i] += 1.0
						return false
					}
					if nw != old {
						st.down[i] = nw
						dirtyDown |= uint64(1) << uint(i)
					}
				}
			}
		}
	}

	// Count definitely-blocked cells across the full cell grid (both axes combined).
	defBlocks := 0
	for _, cs := range st.cells {
		if cs.Bits() == 1 {
			defBlocks++
		}
	}
	if defBlocks > r.maxBlocks {
		return false
	}
	if defBlocks > priorDefBlocks && isBoardDisconnected(st.cells, n) {
		return false
	}
	return true
}

func (r *cspRunner) bumpWeight(dir Direction, idx int) {
	if dir == DirectionHorizontal {
		r.rowW[idx] += 1.0
	} else {
		r.colW[idx] += 1.0
	}
}

// isBoardDisconnected checks whether definitely-blocked cells split the remaining
// cells into more than one 4-connected component using a stack-allocated BFS.
func isBoardDisconnected(cells []primitives.CharSet, n int) bool {
	total := n * n
	var visited [64 * 64]bool
	var queue [64 * 64]int
	var visSlice []bool
	var qSlice []int
	if total <= len(visited) {
		visSlice = visited[:total]
		qSlice = queue[:0]
	} else {
		visSlice = make([]bool, total)
		qSlice = make([]int, 0, total)
	}

	start := -1
	nonBlocked := 0
	for i := range total {
		if cells[i].Bits() != 1 {
			nonBlocked++
			if start == -1 {
				start = i
			}
		}
	}
	if start == -1 {
		return true
	}

	visSlice[start] = true
	qSlice = append(qSlice, start)
	reached := 0
	for head := 0; head < len(qSlice); head++ {
		cur := qSlice[head]
		reached++
		row, col := cur/n, cur%n
		if row > 0 {
			nb := cur - n
			if !visSlice[nb] && cells[nb].Bits() != 1 {
				visSlice[nb] = true
				qSlice = append(qSlice, nb)
			}
		}
		if row+1 < n {
			nb := cur + n
			if !visSlice[nb] && cells[nb].Bits() != 1 {
				visSlice[nb] = true
				qSlice = append(qSlice, nb)
			}
		}
		if col > 0 {
			nb := cur - 1
			if !visSlice[nb] && cells[nb].Bits() != 1 {
				visSlice[nb] = true
				qSlice = append(qSlice, nb)
			}
		}
		if col+1 < n {
			nb := cur + 1
			if !visSlice[nb] && cells[nb].Bits() != 1 {
				visSlice[nb] = true
				qSlice = append(qSlice, nb)
			}
		}
	}
	return reached != nonBlocked
}

func (r *cspRunner) search(ctx context.Context, st *cspState, yield func(Grid) bool) bool {
	n := r.n
	for {
		if ctx.Err() != nil || r.stoppedByCaller || r.hitRestartLimit {
			return false
		}

		// Snap nearly-decided lines directly to concrete lines in a single step
		// rather than branching cell-by-cell through them.
		if dir, lineIdx, ok := r.findTightLine(st, 8); ok {
			return r.branchConcreteLine(ctx, st, dir, lineIdx, yield)
		}

		row, col := r.selectCell(st)
		if row == -1 {
			return r.verifyAndYieldLeaf(st, yield)
		}

		bestBit := r.pickBestCellBit(st, row, col)
		cellIdx := row*n + col
		ch := rune(kBlockedRune + bestBit)

		// Left branch: cell(row, col) = ch.
		nextRow := st.across[row].Filter(ch, col)
		if nextRow.MaxPossibilities() > 0 {
			nextCol := st.down[col].Filter(ch, row)
			if nextCol.MaxPossibilities() > 0 {
				child := st.clone()
				child.cells[cellIdx] = primitives.CharSetFromBits(uint32(1) << uint(bestBit))
				child.across[row] = nextRow
				child.down[col] = nextCol

				if r.propagate(ctx, child, uint64(1)<<uint(row), uint64(1)<<uint(col)) {
					r.search(ctx, child, yield)
					if r.stoppedByCaller || ctx.Err() != nil || r.hitRestartLimit {
						return false
					}
				} else {
					r.restartConflicts++
					if r.conflictLimit > 0 && r.restartConflicts >= r.conflictLimit {
						r.hitRestartLimit = true
						return false
					}
				}
			}
		}

		// Right branch (in-place on owned st): cell(row, col) != ch.
		remCS := primitives.CharSetFromBits(st.cells[cellIdx].Bits() &^ (uint32(1) << uint(bestBit)))
		if remCS.IsEmpty() {
			r.rowW[row] += 1.0
			r.colW[col] += 1.0
			r.restartConflicts++
			if r.conflictLimit > 0 && r.restartConflicts >= r.conflictLimit {
				r.hitRestartLimit = true
			}
			return false
		}

		var remRow, remCol primitives.PossibleLines
		if single, ok := remCS.SingleRune(); ok {
			remRow = st.across[row].Filter(single, col)
			remCol = st.down[col].Filter(single, row)
		} else {
			remRow = st.across[row].FilterAny(&remCS, col)
			remCol = st.down[col].FilterAny(&remCS, row)
		}
		if remRow.MaxPossibilities() == 0 || remCol.MaxPossibilities() == 0 {
			r.rowW[row] += 1.0
			r.colW[col] += 1.0
			r.restartConflicts++
			if r.conflictLimit > 0 && r.restartConflicts >= r.conflictLimit {
				r.hitRestartLimit = true
			}
			return false
		}

		st.cells[cellIdx] = remCS
		st.across[row] = remRow
		st.down[col] = remCol
		if !r.propagate(ctx, st, uint64(1)<<uint(row), uint64(1)<<uint(col)) {
			r.restartConflicts++
			if r.conflictLimit > 0 && r.restartConflicts >= r.conflictLimit {
				r.hitRestartLimit = true
			}
			return false
		}
	}
}

func (r *cspRunner) findTightLine(st *cspState, threshold int64) (Direction, int, bool) {
	bestPoss := threshold + 1
	bestDir := DirectionHorizontal
	bestIdx := -1
	for i := range r.n {
		if p := st.across[i].MaxPossibilities(); p >= 2 && p < bestPoss {
			bestPoss = p
			bestDir = DirectionHorizontal
			bestIdx = i
		}
		if p := st.down[i].MaxPossibilities(); p >= 2 && p < bestPoss {
			bestPoss = p
			bestDir = DirectionVertical
			bestIdx = i
		}
	}
	return bestDir, bestIdx, bestIdx != -1
}

func (r *cspRunner) branchConcreteLine(ctx context.Context, st *cspState, dir Direction, idx int, yield func(Grid) bool) bool {
	var line primitives.PossibleLines
	if dir == DirectionHorizontal {
		line = st.across[idx]
	} else {
		line = st.down[idx]
	}

	var attempts []primitives.ConcreteLine
	for cl := range line.Iterate() {
		attempts = append(attempts, cl)
	}
	if len(attempts) > 1 {
		r.rng.Shuffle(len(attempts), func(i, j int) {
			attempts[i], attempts[j] = attempts[j], attempts[i]
		})
	}

	for _, attempt := range attempts {
		if ctx.Err() != nil || r.stoppedByCaller || r.hitRestartLimit {
			return false
		}
		// Reject intra-line duplicate words immediately.
		dup := false
		for i := range attempt.Words {
			for j := i + 1; j < len(attempt.Words); j++ {
				if attempt.Words[i] == attempt.Words[j] {
					dup = true
					break
				}
			}
			if dup {
				break
			}
		}
		if dup {
			continue
		}

		child := st.clone()
		def := primitives.MakeDefinite(attempt)
		var dAcross, dDown uint64
		if dir == DirectionHorizontal {
			child.across[idx] = def
			dAcross = uint64(1) << uint(idx)
		} else {
			child.down[idx] = def
			dDown = uint64(1) << uint(idx)
		}

		if r.propagate(ctx, child, dAcross, dDown) {
			r.search(ctx, child, yield)
			if r.stoppedByCaller || ctx.Err() != nil || r.hitRestartLimit {
				return false
			}
		} else {
			r.restartConflicts++
			if r.conflictLimit > 0 && r.restartConflicts >= r.conflictLimit {
				r.hitRestartLimit = true
				return false
			}
		}
	}
	return true
}

func (r *cspRunner) verifyAndYieldLeaf(st *cspState, yield func(Grid) bool) bool {
	n := r.n
	across := make([][]rune, n)
	wordSeen := make(map[string]struct{}, 2*n)
	blocks := 0

	for i := range n {
		if st.across[i].MaxPossibilities() != 1 || st.down[i].MaxPossibilities() != 1 {
			return true
		}
		a := st.across[i].FirstOrNull()
		d := st.down[i].FirstOrNull()
		if a == nil || d == nil {
			return true
		}
		if slices.Equal(a.Line, d.Line) {
			return true
		}
		for _, w := range a.Words {
			if _, dup := wordSeen[w]; dup {
				return true
			}
			wordSeen[w] = struct{}{}
		}
		for _, w := range d.Words {
			if _, dup := wordSeen[w]; dup {
				return true
			}
			wordSeen[w] = struct{}{}
		}
		for _, ch := range a.Line {
			if ch == kBlockedRune {
				blocks++
			}
		}
		across[i] = slices.Clone(a.Line)
	}

	if blocks > r.maxBlocks || isBoardDisconnected(st.cells, n) {
		return true
	}

	grid := NewGrid(across)
	repr := grid.Repr()
	if _, dup := r.seen[repr]; dup {
		return true
	}
	r.seen[repr] = struct{}{}
	r.restartConflicts = 0
	if !yield(grid) {
		r.stoppedByCaller = true
		return false
	}
	return true
}

// selectCell chooses the next undecided cell using dom-wdeg-focus: combining
// conflict-weighted degree with line focusing so search completes tight lines
// while steering toward bottleneck crossings.
func (r *cspRunner) selectCell(st *cspState) (int, int) {
	n := r.n
	var logRowBuf, logColBuf [64]float64
	var logRow, logCol []float64
	if n <= len(logRowBuf) {
		logRow = logRowBuf[:n]
		logCol = logColBuf[:n]
	} else {
		logRow = make([]float64, n)
		logCol = make([]float64, n)
	}

	for i := range n {
		if ap := st.across[i].MaxPossibilities(); ap > 1 {
			logRow[i] = math.Log2(float64(ap))
		}
		if dp := st.down[i].MaxPossibilities(); dp > 1 {
			logCol[i] = math.Log2(float64(dp))
		}
	}

	bestR, bestC := -1, -1
	bestScore := math.MaxFloat64
	ties := 0

	for row := range n {
		for col := range n {
			cnt := st.cells[row*n+col].Count()
			if cnt <= 1 {
				continue
			}
			w := r.rowW[row] + r.colW[col]
			var score float64
			if cnt == 2 {
				score = 1.0 / w
			} else {
				score = (float64(cnt) * (1.0 + wdegFocusFactor*math.Min(logRow[row], logCol[col]))) / w
			}

			if score < bestScore-1e-9 {
				bestScore = score
				bestR, bestC = row, col
				ties = 1
			} else if math.Abs(score-bestScore) <= 1e-9 {
				ties++
				if r.rng.IntN(ties) == 0 {
					bestR, bestC = row, col
				}
			}
		}
	}
	return bestR, bestC
}

// pickBestCellBit picks the highest-scoring candidate character bit (0 = '`', 1..26 = 'a'..'z')
// for (row, col) using preferred-weighted crossing support (LCV), placing the block character
// relative to the best letter score to avoid BlockBetween O(W^k) count inflation.
func (r *cspRunner) pickBestCellBit(st *cspState, row, col int) int {
	n := r.n
	cs := st.cells[row*n+col]
	bitsMask := cs.Bits()

	r.rowCnt = [27]int64{}
	r.rowPref = [27]int64{}
	r.colCnt = [27]int64{}
	r.colPref = [27]int64{}
	st.across[row].CharCountsAt(&r.rowCnt, &r.rowPref, col)
	st.down[col].CharCountsAt(&r.colCnt, &r.colPref, row)

	bestBit := -1
	bestScore := -1e30
	bestLetterScore := -1e18
	hasBlock := false

	for bitsMask != 0 {
		b := bits.TrailingZeros32(bitsMask)
		bitsMask &^= uint32(1) << uint(b)

		if b == 0 {
			hasBlock = true
			continue
		}

		rc := r.rowCnt[b]
		cc := r.colCnt[b]
		var sc float64
		if rc <= 0 || cc <= 0 {
			sc = -1e12
		} else {
			effR := float64(rc-r.rowPref[b]) + lcvPrefWeight*float64(r.rowPref[b])
			effC := float64(cc-r.colPref[b]) + lcvPrefWeight*float64(r.colPref[b])
			sc = math.Log(effR) + math.Log(effC)
		}
		if sc > bestLetterScore {
			bestLetterScore = sc
		}
		if sc > -1e8 {
			sc += r.rng.Float64() * lcvJitter
		}
		if sc > bestScore {
			bestScore = sc
			bestBit = b
		}
	}

	if hasBlock {
		var sc float64
		if n < 2*r.minWordLen+1 {
			// Lines cannot contain BlockBetween, so block counts are strictly linear O(W).
			// Subtract ~2*ln(7.5) to adjust for 1 block bucket vs 26 letter buckets.
			rc := r.rowCnt[0]
			cc := r.colCnt[0]
			if rc <= 0 || cc <= 0 {
				sc = -1e12
			} else {
				effR := float64(rc-r.rowPref[0]) + lcvPrefWeight*float64(r.rowPref[0])
				effC := float64(cc-r.colPref[0]) + lcvPrefWeight*float64(r.colPref[0])
				sc = math.Log(effR) + math.Log(effC) - 4.0
			}
		} else if bestLetterScore < -1e15 {
			sc = 0
		} else {
			// When BlockBetween is possible, raw block counts grow as O(W^k);
			// calibrate relative to the best letter score instead.
			sc = bestLetterScore - lcvBlockPenalty
		}

		rowDefB, colDefB, totDefB := 0, 0, 0
		for i := range n {
			if st.cells[row*n+i].Bits() == 1 {
				rowDefB++
			}
			if st.cells[i*n+col].Bits() == 1 {
				colDefB++
			}
		}
		for _, cell := range st.cells {
			if cell.Bits() == 1 {
				totDefB++
			}
		}
		rowNeedsB := st.across[row].MinBlocks() > rowDefB
		colNeedsB := st.down[col].MinBlocks() > colDefB
		if rowNeedsB && colNeedsB {
			sc += sharedBlockBoost
		} else if rowNeedsB || colNeedsB {
			sc += singleBlockBoost
		}
		if r.maxBlocks-totDefB <= 2 {
			sc -= budgetBrakePen
		}
		if sc > -1e8 {
			sc += r.rng.Float64() * lcvJitter
		}
		if sc > bestScore {
			bestBit = 0
		}
	}

	return bestBit
}
