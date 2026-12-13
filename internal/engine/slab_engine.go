package engine

import (
	"context"
	"math"
	"math/bits"
	"math/rand/v2"
)

const (
	stStart     = 0 // only blocks seen so far
	stAfterWord = 1 // just ended a word (must place block before another word)
	stReady     = 2 // >=1 word seen and last cell was a block

	satLimit  = int64(1<<62 - 1)
	infBlocks = 120

	maxBlockPercent  = 25
	lubyRestartBase  = 48
	lcvPrefWeight    = 5.0
	lcvBlockPenalty  = 2.5
	lcvLinearOffset  = 4.0
	lcvJitter        = 0.5
	wdegFocusFactor  = 0.45
	sharedBlockBoost = 2.8
	singleBlockBoost = 0.5
	budgetBrakePen   = 3.0
)

func satAdd(a, b int64) int64 {
	if a >= satLimit-b {
		return satLimit
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi != 0 || lo >= uint64(satLimit) {
		return satLimit
	}
	return int64(lo)
}

// Config configures SlabEngine construction.
type Config struct {
	SideLength      int
	MinWordLen      int
	MaxWordLen      int
	MaxBlockPercent int
	Forbid2x2Blocks bool
}

type slabSlotState struct {
	offset  uint32 // index in SlabEngine.slab for chunk firstNZ
	count   int32
	firstNZ int16
	lastNZ  int16
	stamp   uint32 // decision-level stamp enabling in-place reuse within a level
}

type lineState struct {
	patternFixed  bool
	blockPossible uint32
	blockDefinite uint32
	minBlocks     uint8
	maxLineBlocks uint8
	activeSlots   slotMask
	definiteSlots slotMask
	claimedSlots  slotMask
	maxPoss       int64
}

type slabSlotUndo struct {
	slotIdx uint32
	state   slabSlotState
}

type chunkUndo struct {
	slabIdx uint32
	oldVal  uint64
}

type lineMetaUndo struct {
	lineIdx uint8
	state   lineState
}

type cellUndo struct {
	r, c    uint8
	oldMask CharMask
}

type slabMark struct {
	slabTop  uint32
	slotLen  int
	chunkLen int
	lineLen  int
	cellLen  int
	usedLen  int
	defBlk   int
	stamp    uint32
}

// SlabEngine is a zero-allocation-per-solve joint crossword generator backed by an
// O(N^2) Segment-DAG automaton and a Level-Stamped Bump-Slab Arena:
//   - Each line factors all valid block patterns into <= C(N-minLen+2, 2) word slots
//     (91 at N=15) and enforces exact GAC via a 3-state forward-backward DP.
//   - Slot word bitsets live in a preallocated, pointer-free []uint64 bump-slab:
//     multiple filters to the same slot within one decision level mutate in-place,
//     single-word removals use 1-chunk undo on non-base slices, and backtracking
//     frees slab memory in O(1) via slabTop = mark.slabTop.
//   - Search combines worklist AC-3, persistent FilterMaxBlocks tightening, 2-way
//     cell branching with tight-line snapping, dom-wdeg-focus variable ordering,
//     DP-weighted preferred LCV, optional 2x2 block-clump propagation, and Luby
//     restarts with persistent wdeg weights.
type SlabEngine struct {
	cfg       Config
	index     *WordIndex
	schema    *DAGSchema
	n         int
	numLines  int
	numSlots  int
	maskWords int
	maxBlocks int
	forbid2x2 bool

	// Preallocated pointer-free bump-slab arena (reused across restarts and solves).
	slab       []uint64
	slabTop    uint32
	initSlabSz uint32
	curStamp   uint32

	slots     []slabSlotState
	initSlots []slabSlotState
	lines     []lineState
	initLines []lineState

	cellMask  [MaxGridSize][MaxGridSize]CharMask
	defBlocks int
	usedWords []uint64

	dirtyLines     uint64
	dirtyPos       [2 * MaxGridSize]uint32
	changedSlotPos [2 * MaxGridSize]uint32

	// Lightweight trail stacks (reused across restarts and solves).
	slotTrail  []slabSlotUndo
	chunkTrail []chunkUndo
	lineTrail  []lineMetaUndo
	cellTrail  []cellUndo
	usedTrail  []uint32

	// dom/wdeg conflict weights (persist across Luby restarts).
	rowW [MaxGridSize]float64
	colW [MaxGridSize]float64

	// Reusable scratch buffers for LCV scoring (zero heap allocations).
	rowTot  [26]float64
	rowPref [26]float64
	colTot  [26]float64
	colPref [26]float64

	// Per-Solve state.
	rng              *rand.Rand
	seen             map[string]struct{}
	stoppedByCaller  bool
	restartConflicts int64
	conflictLimit    int64
	hitRestartLimit  bool
	nodes            uint64
}

// NewSlabEngine builds a reusable SlabEngine for the given WordIndex and Config.
func NewSlabEngine(idx *WordIndex, cfg Config) *SlabEngine {
	if cfg.SideLength <= 0 || cfg.SideLength > MaxGridSize {
		return &SlabEngine{}
	}
	if cfg.MinWordLen <= 0 {
		cfg.MinWordLen = 3
	}
	if cfg.MaxWordLen <= 0 || cfg.MaxWordLen > cfg.SideLength {
		cfg.MaxWordLen = cfg.SideLength
	}
	if cfg.MaxBlockPercent <= 0 {
		cfg.MaxBlockPercent = maxBlockPercent
	}

	n := cfg.SideLength
	schema := NewDAGSchema(idx, n, cfg.MinWordLen, cfg.MaxWordLen)
	numLines := 2 * n
	numSlots := len(schema.Slots)

	// Store each word-length's read-only AllMask once at the bottom of the slab.
	baseLenOffsets := make([]uint32, n+1)
	var baseSize uint32
	for l := cfg.MinWordLen; l <= cfg.MaxWordLen; l++ {
		if l < len(idx.Buckets) {
			baseLenOffsets[l] = baseSize
			baseSize += uint32(idx.Buckets[l].NumChunks)
		}
	}

	// Start with a modest slab that grows smoothly on demand so small grids
	// allocate minimal memory while large grids reuse the grown slab across restarts.
	slabCap := max(uint32(4096), baseSize*16)

	e := &SlabEngine{
		cfg:        cfg,
		index:      idx,
		schema:     schema,
		n:          n,
		numLines:   numLines,
		numSlots:   numSlots,
		maskWords:  schema.MaskWords,
		maxBlocks:  (n * n * cfg.MaxBlockPercent) / 100,
		forbid2x2:  cfg.Forbid2x2Blocks,
		slab:       make([]uint64, slabCap),
		initSlabSz: baseSize,
		slabTop:    baseSize,
		slots:      make([]slabSlotState, numLines*numSlots),
		initSlots:  make([]slabSlotState, numLines*numSlots),
		lines:      make([]lineState, numLines),
		initLines:  make([]lineState, numLines),
		usedWords:  make([]uint64, (idx.TotalWords+63)/64),
		slotTrail:  make([]slabSlotUndo, 0, 512),
		chunkTrail: make([]chunkUndo, 0, 256),
		lineTrail:  make([]lineMetaUndo, 0, 256),
		cellTrail:  make([]cellUndo, 0, 256),
		usedTrail:  make([]uint32, 0, 64),
	}

	for l := cfg.MinWordLen; l <= cfg.MaxWordLen; l++ {
		if l < len(idx.Buckets) {
			b := &idx.Buckets[l]
			if b.NumChunks > 0 {
				copy(e.slab[baseLenOffsets[l]:baseLenOffsets[l]+uint32(b.NumChunks)], b.AllMask)
			}
		}
	}

	var allEnabled slotMask
	for sid := range numSlots {
		allEnabled[sid>>6] |= uint64(1) << uint(sid&63)
	}
	allBlocks := (uint32(1) << uint(n)) - 1

	initMaxLineB := uint8(max(0, n-cfg.MinWordLen))
	for l := range numLines {
		baseSlot := l * numSlots
		for sid, sp := range schema.Slots {
			b := &idx.Buckets[sp.Len]
			e.initSlots[baseSlot+sid] = slabSlotState{
				offset:  baseLenOffsets[sp.Len],
				count:   int32(b.Count),
				firstNZ: 0,
				lastNZ:  int16(b.NumChunks - 1),
				stamp:   0, // read-only base; first write at stamp >= 1 copies into bump-slab
			}
		}
		e.initLines[l] = lineState{
			blockPossible: allBlocks,
			maxLineBlocks: initMaxLineB,
			activeSlots:   allEnabled,
		}
	}

	copy(e.slots, e.initSlots)
	copy(e.lines, e.initLines)
	if numSlots > 0 && e.runDP(0, false, int(initMaxLineB)) {
		for l := range numLines {
			e.initLines[l] = e.lines[0]
		}
	} else {
		for l := range numLines {
			e.initLines[l].maxPoss = 0
		}
	}

	return e
}

func (e *SlabEngine) ensureSlab(need uint32) {
	if e.slabTop+need <= uint32(len(e.slab)) {
		return
	}
	newCap := uint32(len(e.slab)) * 2
	for newCap < e.slabTop+need {
		newCap *= 2
	}
	ns := make([]uint64, newCap)
	copy(ns[:e.slabTop], e.slab[:e.slabTop])
	e.slab = ns
}

func (e *SlabEngine) reset() {
	e.slabTop = e.initSlabSz
	e.curStamp = 1
	copy(e.slots, e.initSlots)
	copy(e.lines, e.initLines)
	clear(e.usedWords)
	e.slotTrail = e.slotTrail[:0]
	e.chunkTrail = e.chunkTrail[:0]
	e.lineTrail = e.lineTrail[:0]
	e.cellTrail = e.cellTrail[:0]
	e.usedTrail = e.usedTrail[:0]
	e.dirtyLines = 0
	e.defBlocks = 0

	allPos := (uint32(1) << uint(e.n)) - 1
	for r := range e.n {
		for c := range e.n {
			e.cellMask[r][c] = FullCharMask
		}
	}
	for l := range e.numLines {
		e.dirtyLines |= uint64(1) << uint(l)
		e.dirtyPos[l] = allPos
		e.changedSlotPos[l] = allPos
	}
}

func (e *SlabEngine) mark() slabMark {
	m := slabMark{
		slabTop:  e.slabTop,
		slotLen:  len(e.slotTrail),
		chunkLen: len(e.chunkTrail),
		lineLen:  len(e.lineTrail),
		cellLen:  len(e.cellTrail),
		usedLen:  len(e.usedTrail),
		defBlk:   e.defBlocks,
		stamp:    e.curStamp,
	}
	e.curStamp++
	return m
}

func (e *SlabEngine) undo(m slabMark) {
	// Unwind 1-chunk in-place bit edits before restoring slot descriptors.
	for i := len(e.chunkTrail) - 1; i >= m.chunkLen; i-- {
		u := e.chunkTrail[i]
		e.slab[u.slabIdx] = u.oldVal
	}
	e.chunkTrail = e.chunkTrail[:m.chunkLen]

	for i := len(e.slotTrail) - 1; i >= m.slotLen; i-- {
		u := e.slotTrail[i]
		e.slots[u.slotIdx] = u.state
	}
	e.slotTrail = e.slotTrail[:m.slotLen]

	for i := len(e.lineTrail) - 1; i >= m.lineLen; i-- {
		u := e.lineTrail[i]
		e.lines[u.lineIdx] = u.state
	}
	e.lineTrail = e.lineTrail[:m.lineLen]

	for i := len(e.cellTrail) - 1; i >= m.cellLen; i-- {
		u := e.cellTrail[i]
		e.cellMask[u.r][u.c] = u.oldMask
	}
	e.cellTrail = e.cellTrail[:m.cellLen]

	for i := len(e.usedTrail) - 1; i >= m.usedLen; i-- {
		gid := e.usedTrail[i]
		e.usedWords[gid>>6] &^= uint64(1) << uint(gid&63)
	}
	e.usedTrail = e.usedTrail[:m.usedLen]

	// O(1) bulk free of all bump-slab memory allocated below this decision point.
	e.slabTop = m.slabTop
	e.curStamp = m.stamp
	e.defBlocks = m.defBlk
	e.dirtyLines = 0
	for l := range e.numLines {
		e.dirtyPos[l] = 0
		e.changedSlotPos[l] = 0
	}
}

func (e *SlabEngine) saveLine(l int) {
	e.lineTrail = append(e.lineTrail, lineMetaUndo{
		lineIdx: uint8(l),
		state:   e.lines[l],
	})
}

func (e *SlabEngine) shrinkCell(r, c int, mask CharMask) bool {
	return e.shrinkCellFrom(r, c, mask, -1)
}

func (e *SlabEngine) shrinkCellFrom(r, c int, mask CharMask, skipLine int) bool {
	old := e.cellMask[r][c]
	nw := old & mask
	if nw == old {
		return true
	}
	if nw == 0 {
		e.rowW[r] += 1.0
		e.colW[c] += 1.0
		return false
	}

	e.cellTrail = append(e.cellTrail, cellUndo{r: uint8(r), c: uint8(c), oldMask: old})
	e.cellMask[r][c] = nw

	if r != skipLine {
		e.dirtyLines |= uint64(1) << uint(r)
		e.dirtyPos[r] |= uint32(1) << uint(c)
	}
	colLine := e.n + c
	if colLine != skipLine {
		e.dirtyLines |= uint64(1) << uint(colLine)
		e.dirtyPos[colLine] |= uint32(1) << uint(r)
	}

	if nw == BlockBit && old != BlockBit {
		e.defBlocks++
		if e.defBlocks > e.maxBlocks {
			e.rowW[r] += 1.0
			e.colW[c] += 1.0
			return false
		}
		if e.forbid2x2 && !e.propagateNo2x2(r, c) {
			return false
		}
	}
	return true
}

// propagateNo2x2 enforces zero 2x2 black-square clusters whenever cell (r, c) becomes blocked.
func (e *SlabEngine) propagateNo2x2(r, c int) bool {
	n := e.n
	for dr := -1; dr <= 0; dr++ {
		r0 := r + dr
		if r0 < 0 || r0+1 >= n {
			continue
		}
		for dc := -1; dc <= 0; dc++ {
			c0 := c + dc
			if c0 < 0 || c0+1 >= n {
				continue
			}
			bCnt := 0
			var nonR, nonC int
			for ir := r0; ir <= r0+1; ir++ {
				for ic := c0; ic <= c0+1; ic++ {
					if e.cellMask[ir][ic] == BlockBit {
						bCnt++
					} else {
						nonR, nonC = ir, ic
					}
				}
			}
			if bCnt == 4 {
				e.rowW[r] += 1.0
				e.colW[c] += 1.0
				return false
			}
			if bCnt == 3 && e.cellMask[nonR][nonC].HasBlock() {
				if !e.shrinkCell(nonR, nonC, AllLettersMask) {
					return false
				}
			}
		}
	}
	return true
}

// filterSlot narrows slot (l, sid) by cs at character offset off.
// Within the same decision level (st.stamp == curStamp), it mutates in-place.
// Otherwise it streams into the bump-slab, compacting [newFirst..newLast].
func (e *SlabEngine) filterSlot(l, sid, off int, cs CharMask) (int, bool) {
	letters := cs & AllLettersMask
	if letters == AllLettersMask {
		return int(e.slots[l*e.numSlots+sid].count), false
	}
	sIdx := l*e.numSlots + sid
	st := &e.slots[sIdx]
	if st.count == 0 || st.firstNZ < 0 {
		return 0, false
	}

	lBits := uint32(letters) >> 1
	nAllowed := bits.OnesCount32(lBits)
	if nAllowed == 0 {
		if st.stamp != e.curStamp {
			e.slotTrail = append(e.slotTrail, slabSlotUndo{slotIdx: uint32(sIdx), state: *st})
			st.stamp = e.curStamp
		}
		st.count = 0
		st.firstNZ = -1
		st.lastNZ = -1
		return 0, true
	}

	sp := e.schema.Slots[sid]
	b := &e.index.Buckets[sp.Len]
	posMasks := &b.CharMask[off]

	oldFirst := int(st.firstNZ)
	oldLast := int(st.lastNZ)
	span := oldLast - oldFirst + 1
	inPlace := st.stamp == e.curStamp

	var dstOff uint32
	if inPlace {
		dstOff = st.offset
	} else {
		e.ensureSlab(uint32(span))
		dstOff = e.slabTop
	}
	src := e.slab[st.offset : st.offset+uint32(span)]
	dst := e.slab[dstOff : dstOff+uint32(span)]

	count := 0
	newFirst, newLast := -1, -1
	changed := false

	if nAllowed == 1 {
		cm := posMasks[bits.TrailingZeros32(lBits)][oldFirst : oldLast+1]
		for idx, s := range src {
			if s == 0 {
				dst[idx] = 0
				continue
			}
			v := s & cm[idx]
			dst[idx] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = idx
				}
				newLast = idx
				count += bits.OnesCount64(v)
			}
		}
	} else if nAllowed == 25 {
		dropCh := bits.TrailingZeros32(uint32(0x3ffffff) &^ lBits)
		cm := posMasks[dropCh][oldFirst : oldLast+1]
		for idx, s := range src {
			if s == 0 {
				dst[idx] = 0
				continue
			}
			v := s &^ cm[idx]
			dst[idx] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = idx
				}
				newLast = idx
				count += bits.OnesCount64(v)
			}
		}
	} else if nAllowed > 13 {
		dropBits := uint32(0x3ffffff) &^ lBits
		for idx, s := range src {
			if s == 0 {
				dst[idx] = 0
				continue
			}
			k := oldFirst + idx
			var drop uint64
			for bb := dropBits; bb != 0; bb &= bb - 1 {
				drop |= posMasks[bits.TrailingZeros32(bb)][k]
			}
			v := s &^ drop
			dst[idx] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = idx
				}
				newLast = idx
				count += bits.OnesCount64(v)
			}
		}
	} else {
		for idx, s := range src {
			if s == 0 {
				dst[idx] = 0
				continue
			}
			k := oldFirst + idx
			var keep uint64
			for bb := lBits; bb != 0; bb &= bb - 1 {
				keep |= posMasks[bits.TrailingZeros32(bb)][k]
			}
			v := s & keep
			dst[idx] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = idx
				}
				newLast = idx
				count += bits.OnesCount64(v)
			}
		}
	}

	if !changed {
		return int(st.count), false
	}

	if !inPlace {
		e.slotTrail = append(e.slotTrail, slabSlotUndo{slotIdx: uint32(sIdx), state: *st})
		st.stamp = e.curStamp
		if count > 0 {
			st.offset = dstOff + uint32(newFirst)
			e.slabTop = dstOff + uint32(newLast+1)
		}
	} else if count > 0 {
		st.offset = dstOff + uint32(newFirst)
	}
	st.count = int32(count)
	if count == 0 {
		st.firstNZ = -1
		st.lastNZ = -1
	} else {
		st.firstNZ = int16(oldFirst + newFirst)
		st.lastNZ = int16(oldFirst + newLast)
	}
	return count, true
}

// removeWordFromOtherLines clears word localID of length wordLen from every other active slot.
// Uses lightweight 1-chunk undo on non-base slices (hybrid ChunkTrail + SlabTrail).
func (e *SlabEngine) removeWordFromOtherLines(wordLen, localID, ownerLine, ownerSID int) {
	chunk := localID >> 6
	bit := uint64(1) << uint(localID&63)
	sids := e.schema.SlotsByLen[wordLen]

	for l := range e.numLines {
		ls := &e.lines[l]
		baseSlot := l * e.numSlots
		lineDirty := false
		for _, sid := range sids {
			if l == ownerLine && int(sid) == ownerSID {
				continue
			}
			if (ls.activeSlots[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
				continue
			}
			sIdx := baseSlot + int(sid)
			st := &e.slots[sIdx]
			if st.count == 0 || chunk < int(st.firstNZ) || chunk > int(st.lastNZ) {
				continue
			}
			rel := uint32(chunk - int(st.firstNZ))
			slabIdx := st.offset + rel
			prevWord := e.slab[slabIdx]
			if prevWord&bit == 0 {
				continue
			}

			if st.stamp == e.curStamp {
				// Owned by current level: clear directly.
				e.slab[slabIdx] = prevWord &^ bit
			} else if st.offset >= e.initSlabSz {
				// Non-base slice owned by an ancestor level: record 1-chunk undo + slot undo
				// instead of copying the entire multi-chunk bitset onto the bump-slab.
				e.slotTrail = append(e.slotTrail, slabSlotUndo{slotIdx: uint32(sIdx), state: *st})
				e.chunkTrail = append(e.chunkTrail, chunkUndo{slabIdx: slabIdx, oldVal: prevWord})
				e.slab[slabIdx] = prevWord &^ bit
				// Keep st.stamp unchanged so any subsequent dense filterSlot still copies cleanly.
			} else {
				// Read-only shared base AllMask: copy onto bump-slab before mutating.
				span := uint32(st.lastNZ - st.firstNZ + 1)
				e.ensureSlab(span)
				newOff := e.slabTop
				copy(e.slab[newOff:newOff+span], e.slab[st.offset:st.offset+span])
				e.slabTop += span
				e.slotTrail = append(e.slotTrail, slabSlotUndo{slotIdx: uint32(sIdx), state: *st})
				st.offset = newOff
				st.stamp = e.curStamp
				e.slab[newOff+rel] = prevWord &^ bit
			}

			st.count--
			if st.count == 0 {
				st.firstNZ = -1
				st.lastNZ = -1
			} else {
				for st.firstNZ <= st.lastNZ && e.slab[st.offset] == 0 {
					st.offset++
					st.firstNZ++
				}
				for st.lastNZ >= st.firstNZ && e.slab[st.offset+uint32(st.lastNZ-st.firstNZ)] == 0 {
					st.lastNZ--
				}
			}
			sp := e.schema.Slots[sid]
			e.changedSlotPos[l] |= ((uint32(1) << uint(sp.Len)) - 1) << uint(sp.Start)
			lineDirty = true
		}
		if lineDirty {
			e.dirtyLines |= uint64(1) << uint(l)
		}
	}
}

// runDP runs the exact 3-state forward-backward Segment-DAG DP on line l to compute
// canonical maxPoss, prune unsupported slots/blocks (including those exceeding maxLineBlocks),
// detect definite slots, and compute minBlocks.
func (e *SlabEngine) runDP(l int, recordTrail bool, maxLineBlocks int) bool {
	n := e.n
	ls := &e.lines[l]
	baseSlot := l * e.numSlots

	if ls.patternFixed {
		if ls.blockPossible != ls.blockDefinite {
			return false
		}
		minB := uint8(bits.OnesCount32(ls.blockDefinite))
		if int(minB) > maxLineBlocks {
			return false
		}
		var prod int64 = 1
		for w := range e.maskWords {
			word := ls.activeSlots[w]
			base := w << 6
			for word != 0 {
				tz := bits.TrailingZeros64(word)
				word &= word - 1
				c := int64(e.slots[baseSlot+base+tz].count)
				if c == 0 {
					return false
				}
				prod = satMul(prod, c)
			}
		}
		if prod != ls.maxPoss || ls.definiteSlots != ls.activeSlots || minB != ls.minBlocks {
			if recordTrail {
				e.saveLine(l)
			}
			ls.definiteSlots = ls.activeSlots
			ls.maxPoss = prod
			ls.minBlocks = minB
		}
		return true
	}

	var fwd [MaxGridSize + 1][3]int64
	var bwd [MaxGridSize + 1][3]int64
	var fwdMinB [MaxGridSize + 1][3]uint8
	var bwdMinB [MaxGridSize + 1][3]uint8

	for pos := range n + 1 {
		fwdMinB[pos] = [3]uint8{infBlocks, infBlocks, infBlocks}
		bwdMinB[pos] = [3]uint8{infBlocks, infBlocks, infBlocks}
	}

	blockAllowed := ls.blockPossible
	enabled := ls.activeSlots

	fwd[0][stStart] = 1
	fwdMinB[0][stStart] = 0

	for pos := range n {
		fS := fwd[pos][stStart]
		fA := fwd[pos][stAfterWord]
		fR := fwd[pos][stReady]

		if (blockAllowed & (uint32(1) << uint(pos))) != 0 {
			if fS > 0 {
				fwd[pos+1][stStart] = satAdd(fwd[pos+1][stStart], fS)
				if b := fwdMinB[pos][stStart] + 1; b < fwdMinB[pos+1][stStart] {
					fwdMinB[pos+1][stStart] = b
				}
			}
			fAR := satAdd(fA, fR)
			if fAR > 0 {
				fwd[pos+1][stReady] = satAdd(fwd[pos+1][stReady], fAR)
				minAR := min(fwdMinB[pos][stAfterWord], fwdMinB[pos][stReady])
				if b := minAR + 1; b < fwdMinB[pos+1][stReady] {
					fwdMinB[pos+1][stReady] = b
				}
			}
		}

		inWord := satAdd(fS, fR)
		if inWord > 0 {
			minSR := min(fwdMinB[pos][stStart], fwdMinB[pos][stReady])
			for _, sid := range e.schema.SlotsStartingAt[pos] {
				if (enabled[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
					continue
				}
				c := int64(e.slots[baseSlot+int(sid)].count)
				if c == 0 {
					continue
				}
				end := pos + int(e.schema.Slots[sid].Len)
				fwd[end][stAfterWord] = satAdd(fwd[end][stAfterWord], satMul(inWord, c))
				if minSR < fwdMinB[end][stAfterWord] {
					fwdMinB[end][stAfterWord] = minSR
				}
			}
		}
	}

	if satAdd(fwd[n][stAfterWord], fwd[n][stReady]) == 0 {
		return false
	}
	newMinBlocks := min(fwdMinB[n][stAfterWord], fwdMinB[n][stReady])
	if int(newMinBlocks) > maxLineBlocks {
		return false
	}

	bwd[n][stAfterWord] = 1
	bwd[n][stReady] = 1
	bwdMinB[n][stAfterWord] = 0
	bwdMinB[n][stReady] = 0

	for pos := n - 1; pos >= 0; pos-- {
		if (blockAllowed & (uint32(1) << uint(pos))) != 0 {
			if bwd[pos+1][stStart] > 0 {
				bwd[pos][stStart] = satAdd(bwd[pos][stStart], bwd[pos+1][stStart])
				if b := bwdMinB[pos+1][stStart] + 1; b < bwdMinB[pos][stStart] {
					bwdMinB[pos][stStart] = b
				}
			}
			if bwd[pos+1][stReady] > 0 {
				bwd[pos][stAfterWord] = satAdd(bwd[pos][stAfterWord], bwd[pos+1][stReady])
				bwd[pos][stReady] = satAdd(bwd[pos][stReady], bwd[pos+1][stReady])
				if b := bwdMinB[pos+1][stReady] + 1; b < bwdMinB[pos][stAfterWord] {
					bwdMinB[pos][stAfterWord] = b
				}
				if b := bwdMinB[pos+1][stReady] + 1; b < bwdMinB[pos][stReady] {
					bwdMinB[pos][stReady] = b
				}
			}
		}
		var wordSum int64
		minWordB := uint8(infBlocks)
		for _, sid := range e.schema.SlotsStartingAt[pos] {
			if (enabled[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
				continue
			}
			c := int64(e.slots[baseSlot+int(sid)].count)
			if c == 0 {
				continue
			}
			end := pos + int(e.schema.Slots[sid].Len)
			if bwd[end][stAfterWord] > 0 {
				wordSum = satAdd(wordSum, satMul(c, bwd[end][stAfterWord]))
				if bwdMinB[end][stAfterWord] < minWordB {
					minWordB = bwdMinB[end][stAfterWord]
				}
			}
		}
		if wordSum > 0 {
			bwd[pos][stStart] = satAdd(bwd[pos][stStart], wordSum)
			bwd[pos][stReady] = satAdd(bwd[pos][stReady], wordSum)
			if minWordB < bwdMinB[pos][stStart] {
				bwdMinB[pos][stStart] = minWordB
			}
			if minWordB < bwdMinB[pos][stReady] {
				bwdMinB[pos][stReady] = minWordB
			}
		}
	}

	totalWays := bwd[0][stStart]
	if totalWays == 0 {
		return false
	}
	saturated := totalWays >= satLimit
	capBlocks := maxLineBlocks < n-e.cfg.MinWordLen

	var newActive, newDef slotMask
	var letterSupported uint32
	for sid, sp := range e.schema.Slots {
		if (enabled[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
			continue
		}
		c := int64(e.slots[baseSlot+sid].count)
		if c == 0 {
			continue
		}
		inW := satAdd(fwd[sp.Start][stStart], fwd[sp.Start][stReady])
		end := int(sp.Start) + int(sp.Len)
		outW := bwd[end][stAfterWord]
		if inW == 0 || outW == 0 {
			continue
		}
		if capBlocks {
			minPathB := int(min(fwdMinB[sp.Start][stStart], fwdMinB[sp.Start][stReady])) + int(bwdMinB[end][stAfterWord])
			if minPathB > maxLineBlocks {
				continue
			}
		}
		newActive[sid>>6] |= uint64(1) << uint(sid&63)
		letterSupported |= ((uint32(1) << uint(sp.Len)) - 1) << uint(sp.Start)
		if !saturated && satMul(satMul(inW, c), outW) == totalWays {
			newDef[sid>>6] |= uint64(1) << uint(sid&63)
		}
	}

	var newBlockPoss uint32
	for pos := range n {
		if (blockAllowed & (uint32(1) << uint(pos))) == 0 {
			continue
		}
		bw1 := fwd[pos][stStart] > 0 && bwd[pos+1][stStart] > 0 &&
			(!capBlocks || int(fwdMinB[pos][stStart])+1+int(bwdMinB[pos+1][stStart]) <= maxLineBlocks)
		bw2 := (fwd[pos][stAfterWord] > 0 || fwd[pos][stReady] > 0) && bwd[pos+1][stReady] > 0 &&
			(!capBlocks || int(min(fwdMinB[pos][stAfterWord], fwdMinB[pos][stReady]))+1+int(bwdMinB[pos+1][stReady]) <= maxLineBlocks)
		if bw1 || bw2 {
			newBlockPoss |= uint32(1) << uint(pos)
		}
	}
	if letterSupported == 0 {
		return false
	}
	newBlockDef := newBlockPoss &^ letterSupported
	newFixed := newBlockPoss == newBlockDef
	if newFixed {
		newDef = newActive
		newMinBlocks = uint8(bits.OnesCount32(newBlockDef))
	}

	if newFixed != ls.patternFixed || newBlockPoss != ls.blockPossible || newBlockDef != ls.blockDefinite ||
		newMinBlocks != ls.minBlocks || newActive != ls.activeSlots || newDef != ls.definiteSlots || totalWays != ls.maxPoss {
		if recordTrail {
			e.saveLine(l)
		}
		ls.patternFixed = newFixed
		ls.blockPossible = newBlockPoss
		ls.blockDefinite = newBlockDef
		ls.minBlocks = newMinBlocks
		ls.activeSlots = newActive
		ls.definiteSlots = newDef
		ls.maxPoss = totalWays
	}
	return true
}

func (e *SlabEngine) slotCharsAt(st *slabSlotState, b *LenBucket, pos int, acc CharMask) CharMask {
	missing := (uint32(AllLettersMask) &^ uint32(acc)) >> 1
	if missing == 0 || st.count == 0 || st.firstNZ < 0 {
		return acc
	}
	if st.stamp == 0 {
		return acc | b.PosLetters[pos]
	}
	first := int(st.firstNZ)
	span := int(st.lastNZ) - first + 1
	sl := e.slab[st.offset : st.offset+uint32(span)]
	if st.count <= 32 {
		words := b.Words
		for idx, w := range sl {
			base := (first + idx) << 6
			for w != 0 {
				tz := bits.TrailingZeros64(w)
				w &= w - 1
				ch := words[base+tz][pos] - 'a'
				acc |= CharMask(1) << uint(ch+1)
			}
		}
		return acc
	}
	posMasks := &b.CharMask[pos]
	last := first + span
	for m := missing; m != 0; m &= m - 1 {
		c := bits.TrailingZeros32(m)
		cm := posMasks[c][first:last]
		for idx, v := range sl {
			if v&cm[idx] != 0 {
				acc |= CharMask(1) << uint(c+1)
				break
			}
		}
	}
	return acc
}

func (e *SlabEngine) lineCharsAtMasked(l, pos int, cur CharMask) CharMask {
	ls := &e.lines[l]
	var sup CharMask
	if cur.HasBlock() && (ls.blockPossible&(uint32(1)<<uint(pos))) != 0 {
		sup |= BlockBit
	}
	if (ls.blockDefinite & (uint32(1) << uint(pos))) != 0 {
		return sup
	}
	wantLetters := cur & AllLettersMask
	if wantLetters == 0 {
		return sup
	}
	acc := AllLettersMask &^ wantLetters
	baseSlot := l * e.numSlots
	covering := e.schema.SlotsCovering[pos]

	// Fast O(1) pass over unfiltered base slots first; on most cells this hits
	// AllLettersMask immediately without touching any bitset words.
	for _, sid := range covering {
		if (ls.activeSlots[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
			continue
		}
		st := &e.slots[baseSlot+int(sid)]
		if st.stamp != 0 {
			continue
		}
		sp := e.schema.Slots[sid]
		acc |= e.index.Buckets[sp.Len].PosLetters[pos-int(sp.Start)]
		if acc == AllLettersMask {
			return sup | wantLetters
		}
	}

	for _, sid := range covering {
		if (ls.activeSlots[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
			continue
		}
		st := &e.slots[baseSlot+int(sid)]
		if st.stamp == 0 {
			continue
		}
		sp := e.schema.Slots[sid]
		b := &e.index.Buckets[sp.Len]
		acc = e.slotCharsAt(st, b, pos-int(sp.Start), acc)
		if acc == AllLettersMask {
			return sup | wantLetters
		}
	}
	return sup | (acc & wantLetters)
}

func (e *SlabEngine) isDivided() bool {
	n := e.n
	var blocked [MaxGridSize]uint32
	var visited [MaxGridSize]uint32
	openCount := 0
	startR, startC := -1, -1
	for r := range n {
		for c := range n {
			if e.cellMask[r][c] == BlockBit {
				blocked[r] |= uint32(1) << uint(c)
			} else {
				openCount++
				if startR == -1 {
					startR, startC = r, c
				}
			}
		}
	}
	if openCount == 0 {
		return true
	}

	var queue [MaxGridSize * MaxGridSize]uint16
	head, tail := 0, 0
	queue[tail] = uint16((startR << 5) | startC)
	tail++
	visited[startR] |= uint32(1) << uint(startC)
	reached := 0

	for head < tail {
		v := queue[head]
		head++
		r := int(v >> 5)
		c := int(v & 31)
		reached++
		if r > 0 && ((blocked[r-1]|visited[r-1])&(uint32(1)<<uint(c))) == 0 {
			visited[r-1] |= uint32(1) << uint(c)
			queue[tail] = uint16(((r - 1) << 5) | c)
			tail++
		}
		if r+1 < n && ((blocked[r+1]|visited[r+1])&(uint32(1)<<uint(c))) == 0 {
			visited[r+1] |= uint32(1) << uint(c)
			queue[tail] = uint16(((r + 1) << 5) | c)
			tail++
		}
		if c > 0 && ((blocked[r]|visited[r])&(uint32(1)<<uint(c-1))) == 0 {
			visited[r] |= uint32(1) << uint(c-1)
			queue[tail] = uint16((r << 5) | (c - 1))
			tail++
		}
		if c+1 < n && ((blocked[r]|visited[r])&(uint32(1)<<uint(c+1))) == 0 {
			visited[r] |= uint32(1) << uint(c+1)
			queue[tail] = uint16((r << 5) | (c + 1))
			tail++
		}
	}
	return reached < openCount
}

func (e *SlabEngine) bumpLineWeight(l int) {
	if l < e.n {
		e.rowW[l] += 1.0
	} else {
		e.colW[l-e.n] += 1.0
	}
}

func (e *SlabEngine) propagate() bool {
	n := e.n
	allPos := (uint32(1) << uint(n)) - 1
	priorBlocks := e.defBlocks

	for {
		for e.dirtyLines != 0 {
			l := bits.TrailingZeros64(e.dirtyLines)
			e.dirtyLines &^= uint64(1) << uint(l)
			posMask := e.dirtyPos[l]
			e.dirtyPos[l] = 0
			cPos := e.changedSlotPos[l]
			e.changedSlotPos[l] = 0

			ls := &e.lines[l]
			isRow := l < n
			lineCoord := l
			if !isRow {
				lineCoord = l - n
			}

			prevActive := ls.activeSlots
			prevBlockPoss := ls.blockPossible
			lineMetaDirty := false
			newBlockPoss := ls.blockPossible
			newActive := ls.activeSlots

			for pm := posMask; pm != 0; pm &= pm - 1 {
				pos := bits.TrailingZeros32(pm)
				var cs CharMask
				if isRow {
					cs = e.cellMask[lineCoord][pos]
				} else {
					cs = e.cellMask[pos][lineCoord]
				}
				if !cs.HasBlock() && (newBlockPoss&(uint32(1)<<uint(pos))) != 0 {
					newBlockPoss &^= uint32(1) << uint(pos)
					lineMetaDirty = true
				}
				if !cs.HasAnyLetter() {
					for _, sid := range e.schema.SlotsCovering[pos] {
						if (newActive[sid>>6] & (uint64(1) << uint(sid&63))) != 0 {
							newActive[sid>>6] &^= uint64(1) << uint(sid&63)
							lineMetaDirty = true
						}
					}
				} else if !cs.HasAllLetters() {
					for _, sid := range e.schema.SlotsCovering[pos] {
						if (newActive[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
							continue
						}
						sp := e.schema.Slots[sid]
						cnt, changed := e.filterSlot(l, int(sid), pos-int(sp.Start), cs)
						if changed {
							cPos |= ((uint32(1) << uint(sp.Len)) - 1) << uint(sp.Start)
						}
						if cnt == 0 {
							newActive[sid>>6] &^= uint64(1) << uint(sid&63)
							lineMetaDirty = true
						}
					}
				}
			}

			if lineMetaDirty {
				if ls.patternFixed {
					e.bumpLineWeight(l)
					return false
				}
				e.saveLine(l)
				ls.blockPossible = newBlockPoss
				ls.activeSlots = newActive
			}

			if !e.runDP(l, true, int(ls.maxLineBlocks)) {
				e.bumpLineWeight(l)
				return false
			}

			if ls.activeSlots != prevActive || ls.blockPossible != prevBlockPoss {
				cPos = allPos
			}

			// Claim newly definite singleton words and exclude them from every other slot.
			baseSlot := l * e.numSlots
			for w := range e.maskWords {
				unclaimed := ls.definiteSlots[w] &^ ls.claimedSlots[w]
				base := w << 6
				for unclaimed != 0 {
					tz := bits.TrailingZeros64(unclaimed)
					unclaimed &= unclaimed - 1
					sid := base + tz
					st := &e.slots[baseSlot+sid]
					if st.count != 1 {
						continue
					}
					sp := e.schema.Slots[sid]
					wi := (int(st.firstNZ) << 6) + bits.TrailingZeros64(e.slab[st.offset])
					gid := e.index.Buckets[sp.Len].GlobalIDs[wi]
					if e.usedWords[gid>>6]&(uint64(1)<<uint(gid&63)) != 0 {
						e.bumpLineWeight(l)
						return false
					}
					e.usedWords[gid>>6] |= uint64(1) << uint(gid&63)
					e.usedTrail = append(e.usedTrail, gid)
					e.saveLine(l)
					ls.claimedSlots[w] |= uint64(1) << uint(tz)
					e.removeWordFromOtherLines(int(sp.Len), wi, l, sid)
				}
			}

			// Push line-supported characters back into cell masks for changed positions only.
			for cm := cPos; cm != 0; cm &= cm - 1 {
				pos := bits.TrailingZeros32(cm)
				var r, c int
				if isRow {
					r, c = lineCoord, pos
				} else {
					r, c = pos, lineCoord
				}
				cur := e.cellMask[r][c]
				if cur == BlockBit {
					if (ls.blockPossible & (uint32(1) << uint(pos))) == 0 {
						e.bumpLineWeight(l)
						return false
					}
					continue
				}
				if cur.Count() == 1 {
					if (ls.blockDefinite & (uint32(1) << uint(pos))) != 0 {
						e.bumpLineWeight(l)
						return false
					}
					continue
				}
				sup := e.lineCharsAtMasked(l, pos, cur)
				if sup != cur {
					if !e.shrinkCellFrom(r, c, sup, l) {
						return false
					}
				}
			}
		}

		// Early row[i] != col[i] enforcement when both lines are singleton-decided.
		for i := range n {
			if e.lines[i].maxPoss == 1 && e.lines[n+i].maxPoss == 1 {
				same := true
				for j := range n {
					if e.cellMask[i][j] != e.cellMask[j][i] {
						same = false
						break
					}
				}
				if same {
					e.rowW[i] += 1.0
					e.colW[i] += 1.0
					return false
				}
			}
		}

		// Lower-bound block-budget pruning and per-line FilterMaxBlocks tightening.
		rowMinSum, colMinSum := 0, 0
		for i := range n {
			rowMinSum += int(e.lines[i].minBlocks)
			colMinSum += int(e.lines[n+i].minBlocks)
		}
		if rowMinSum > e.maxBlocks || colMinSum > e.maxBlocks {
			return false
		}

		rowSlack := e.maxBlocks - rowMinSum
		colSlack := e.maxBlocks - colMinSum
		tightened := false
		for l := range e.numLines {
			ls := &e.lines[l]
			if ls.patternFixed {
				continue
			}
			slack := rowSlack
			if l >= n {
				slack = colSlack
			}
			capB := int(ls.minBlocks) + slack
			if capB >= int(ls.maxLineBlocks) || capB >= bits.OnesCount32(ls.blockPossible) {
				continue
			}
			e.saveLine(l)
			ls.maxLineBlocks = uint8(capB)
			prevActive := ls.activeSlots
			prevBlockPoss := ls.blockPossible
			if !e.runDP(l, true, capB) {
				e.bumpLineWeight(l)
				return false
			}
			if ls.activeSlots != prevActive || ls.blockPossible != prevBlockPoss {
				e.changedSlotPos[l] = allPos
				e.dirtyLines |= uint64(1) << uint(l)
				tightened = true
			}
		}
		if !tightened {
			break
		}
	}

	if e.defBlocks > priorBlocks && e.isDivided() {
		return false
	}
	return true
}

// lineCharCounts accumulates DP-path-weighted (total, preferred) support at position pos
// of line l for every letter present in letterBits (26-bit mask, bit 0 = 'a').
// When the line's block pattern is not yet fixed, each active slot covering pos is weighted
// by the number of valid line completions flowing through it (inW * outW), matching the
// exact line-completion distribution without int64 saturation.
func (e *SlabEngine) lineCharCounts(l, pos int, letterBits uint32, tot, pref *[26]float64) {
	*tot = [26]float64{}
	*pref = [26]float64{}
	ls := &e.lines[l]
	baseSlot := l * e.numSlots
	n := e.n

	var fwd [MaxGridSize + 1][3]float64
	var bwd [MaxGridSize + 1][3]float64
	useWeights := !ls.patternFixed
	if useWeights {
		blockAllowed := ls.blockPossible
		enabled := ls.activeSlots
		fwd[0][stStart] = 1
		for p := range n {
			fS := fwd[p][stStart]
			fA := fwd[p][stAfterWord]
			fR := fwd[p][stReady]
			if (blockAllowed & (uint32(1) << uint(p))) != 0 {
				fwd[p+1][stStart] += fS
				fwd[p+1][stReady] += fA + fR
			}
			inWord := fS + fR
			if inWord > 0 {
				for _, sid := range e.schema.SlotsStartingAt[p] {
					if (enabled[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
						continue
					}
					c := e.slots[baseSlot+int(sid)].count
					if c == 0 {
						continue
					}
					end := p + int(e.schema.Slots[sid].Len)
					fwd[end][stAfterWord] += inWord * float64(c)
				}
			}
		}
		bwd[n][stAfterWord] = 1
		bwd[n][stReady] = 1
		for p := n - 1; p >= 0; p-- {
			if (blockAllowed & (uint32(1) << uint(p))) != 0 {
				bwd[p][stStart] += bwd[p+1][stStart]
				bwd[p][stAfterWord] += bwd[p+1][stReady]
				bwd[p][stReady] += bwd[p+1][stReady]
			}
			var wordSum float64
			for _, sid := range e.schema.SlotsStartingAt[p] {
				if (enabled[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
					continue
				}
				c := e.slots[baseSlot+int(sid)].count
				if c == 0 {
					continue
				}
				end := p + int(e.schema.Slots[sid].Len)
				wordSum += float64(c) * bwd[end][stAfterWord]
			}
			bwd[p][stStart] += wordSum
			bwd[p][stReady] += wordSum
		}
	}

	for _, sid := range e.schema.SlotsCovering[pos] {
		if (ls.activeSlots[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
			continue
		}
		st := &e.slots[baseSlot+int(sid)]
		if st.count == 0 || st.firstNZ < 0 {
			continue
		}
		sp := e.schema.Slots[sid]
		weight := 1.0
		if useWeights {
			inW := fwd[sp.Start][stStart] + fwd[sp.Start][stReady]
			outW := bwd[int(sp.Start)+int(sp.Len)][stAfterWord]
			weight = inW * outW
			if weight <= 0 {
				continue
			}
		}

		b := &e.index.Buckets[sp.Len]
		off := pos - int(sp.Start)
		first := int(st.firstNZ)
		span := int(st.lastNZ) - first + 1
		slabOff := st.offset

		if st.count <= 32 {
			numPref := b.NumPref
			words := b.Words
			for idx := range span {
				w := e.slab[slabOff+uint32(idx)]
				base := (first + idx) << 6
				for w != 0 {
					tz := bits.TrailingZeros64(w)
					w &= w - 1
					wi := base + tz
					ch := words[wi][off] - 'a'
					if (letterBits & (uint32(1) << ch)) == 0 {
						continue
					}
					tot[ch] += weight
					if wi < numPref {
						pref[ch] += weight
					}
				}
			}
			continue
		}

		posMasks := &b.CharMask[off]
		fullPref := b.FullPrefChunks
		prefTail := b.PrefTailMask
		hasPref := b.NumPref > 0

		for lb := letterBits; lb != 0; lb &= lb - 1 {
			ch := bits.TrailingZeros32(lb)
			cm := posMasks[ch]
			var cTot, cPref int64
			for idx := range span {
				k := first + idx
				v := e.slab[slabOff+uint32(idx)] & cm[k]
				if v == 0 {
					continue
				}
				ones := int64(bits.OnesCount64(v))
				cTot += ones
				if hasPref {
					if k < fullPref {
						cPref += ones
					} else if k == fullPref && prefTail != 0 {
						cPref += int64(bits.OnesCount64(v & prefTail))
					}
				}
			}
			if cTot > 0 {
				tot[ch] += float64(cTot) * weight
				if cPref > 0 {
					pref[ch] += float64(cPref) * weight
				}
			}
		}
	}
}

// linearBlockSupport returns (total, preferred) word counts across active slots in line l
// that leave position pos blocked (exact when N < 2*minWordLen + 1).
func (e *SlabEngine) linearBlockSupport(l, pos int) (int64, int64) {
	ls := &e.lines[l]
	baseSlot := l * e.numSlots
	var tot, pref int64
	for sid, sp := range e.schema.Slots {
		if (ls.activeSlots[sid>>6] & (uint64(1) << uint(sid&63))) == 0 {
			continue
		}
		if pos >= int(sp.Start) && pos < int(sp.Start)+int(sp.Len) {
			continue
		}
		st := &e.slots[baseSlot+sid]
		if st.count == 0 || st.firstNZ < 0 {
			continue
		}
		tot += int64(st.count)
		b := &e.index.Buckets[sp.Len]
		if b.NumPref > 0 {
			first := int(st.firstNZ)
			last := int(st.lastNZ)
			limit := min(last, b.FullPrefChunks-1)
			for k := first; k <= limit; k++ {
				pref += int64(bits.OnesCount64(e.slab[st.offset+uint32(k-first)]))
			}
			if b.PrefTailMask != 0 && b.FullPrefChunks >= first && b.FullPrefChunks <= last {
				pref += int64(bits.OnesCount64(e.slab[st.offset+uint32(b.FullPrefChunks-first)] & b.PrefTailMask))
			}
		}
	}
	return tot, pref
}

// selectCell chooses the next undecided cell using dom-wdeg-focus.
func (e *SlabEngine) selectCell() (int, int) {
	n := e.n
	var logRow, logCol [MaxGridSize]float64
	for i := range n {
		if ap := e.lines[i].maxPoss; ap > 1 {
			logRow[i] = math.Log2(float64(ap))
		}
		if dp := e.lines[n+i].maxPoss; dp > 1 {
			logCol[i] = math.Log2(float64(dp))
		}
	}

	bestR, bestC := -1, -1
	bestScore := math.MaxFloat64
	ties := 0

	for r := range n {
		for c := range n {
			cnt := e.cellMask[r][c].Count()
			if cnt <= 1 {
				continue
			}
			w := e.rowW[r] + e.colW[c]
			var score float64
			if cnt == 2 {
				score = 1.0 / w
			} else {
				score = (float64(cnt) * (1.0 + wdegFocusFactor*math.Min(logRow[r], logCol[c]))) / w
			}
			if score < bestScore-1e-9 {
				bestScore = score
				bestR, bestC = r, c
				ties = 1
			} else if math.Abs(score-bestScore) <= 1e-9 {
				ties++
				if e.rng.IntN(ties) == 0 {
					bestR, bestC = r, c
				}
			}
		}
	}
	return bestR, bestC
}

const tightSlotMax = 8

// findTightSlot returns the tightest undecided slot on a pattern-fixed line with
// 2 <= maxPoss <= tightSlotMax, or (-1, -1) if none exists.
func (e *SlabEngine) findTightSlot() (int, int) {
	bestL, bestSID := -1, -1
	bestCount := int32(tightSlotMax + 1)
	ties := 0

	for l := range e.numLines {
		ls := &e.lines[l]
		if !ls.patternFixed || ls.maxPoss < 2 || ls.maxPoss > tightSlotMax {
			continue
		}
		baseSlot := l * e.numSlots
		for w := range e.maskWords {
			word := ls.activeSlots[w]
			base := w << 6
			for word != 0 {
				tz := bits.TrailingZeros64(word)
				word &= word - 1
				sid := base + tz
				cnt := e.slots[baseSlot+sid].count
				if cnt < 2 || cnt > tightSlotMax {
					continue
				}
				if cnt < bestCount {
					bestCount = cnt
					bestL, bestSID = l, sid
					ties = 1
				} else if cnt == bestCount {
					ties++
					if e.rng.IntN(ties) == 0 {
						bestL, bestSID = l, sid
					}
				}
			}
		}
	}
	return bestL, bestSID
}

// snapTightSlot branches directly over the <= tightSlotMax candidate words of definite slot (l, sid),
// trying preferred words (shuffled) before obscure words (shuffled).
func (e *SlabEngine) snapTightSlot(ctx context.Context, l, sid int, yield func([][]rune) bool) bool {
	sp := e.schema.Slots[sid]
	b := &e.index.Buckets[sp.Len]
	st := e.slots[l*e.numSlots+sid]
	if st.count <= 0 || st.firstNZ < 0 {
		e.recordConflict()
		return false
	}

	var prefIDs [tightSlotMax]int
	var obscIDs [tightSlotMax]int
	nPref, nObsc := 0, 0

	first := int(st.firstNZ)
	span := int(st.lastNZ) - first + 1
	for idx := range span {
		w := e.slab[st.offset+uint32(idx)]
		base := (first + idx) << 6
		for w != 0 {
			tz := bits.TrailingZeros64(w)
			w &= w - 1
			wi := base + tz
			if wi < b.NumPref {
				if nPref < tightSlotMax {
					prefIDs[nPref] = wi
					nPref++
				}
			} else {
				if nObsc < tightSlotMax {
					obscIDs[nObsc] = wi
					nObsc++
				}
			}
		}
	}

	// Fisher-Yates shuffle each tier independently.
	for i := nPref - 1; i > 0; i-- {
		j := e.rng.IntN(i + 1)
		prefIDs[i], prefIDs[j] = prefIDs[j], prefIDs[i]
	}
	for i := nObsc - 1; i > 0; i-- {
		j := e.rng.IntN(i + 1)
		obscIDs[i], obscIDs[j] = obscIDs[j], obscIDs[i]
	}

	var ordered [tightSlotMax]int
	nOrd := 0
	for i := range nPref {
		ordered[nOrd] = prefIDs[i]
		nOrd++
	}
	for i := range nObsc {
		ordered[nOrd] = obscIDs[i]
		nOrd++
	}

	n := e.n
	isRow := l < n
	lineCoord := l
	if !isRow {
		lineCoord = l - n
	}
	start := int(sp.Start)
	wordLen := int(sp.Len)

	for i := range nOrd {
		wi := ordered[i]
		gid := b.GlobalIDs[wi]
		if e.usedWords[gid>>6]&(uint64(1)<<uint(gid&63)) != 0 {
			continue
		}
		word := b.Words[wi]

		m := e.mark()
		ok := true
		for k := range wordLen {
			bit := CharMask(1) << uint(word[k]-'a'+1)
			if isRow {
				if !e.shrinkCell(lineCoord, start+k, bit) {
					ok = false
					break
				}
			} else {
				if !e.shrinkCell(start+k, lineCoord, bit) {
					ok = false
					break
				}
			}
		}
		if ok && e.propagate() {
			e.search(ctx, yield)
			e.undo(m)
			if e.stoppedByCaller || e.hitRestartLimit || ctx.Err() != nil {
				return false
			}
		} else {
			e.undo(m)
			if e.recordConflict() {
				return false
			}
		}
	}
	return false
}

// pickBestCellBit chooses the highest-scoring candidate bit (0 = '`', 1..26 = 'a'..'z')
// for cell (r, c) using preferred-weighted crossing LCV and grammar-aware block calibration.
func (e *SlabEngine) pickBestCellBit(r, c int) int {
	n := e.n
	cs := e.cellMask[r][c]
	lBits := uint32(cs&AllLettersMask) >> 1
	hasBlock := cs.HasBlock()

	bestBit := -1
	bestScore := -1e30
	bestLetterScore := -1e18

	if lBits != 0 {
		e.lineCharCounts(r, c, lBits, &e.rowTot, &e.rowPref)
		e.lineCharCounts(n+c, r, lBits, &e.colTot, &e.colPref)

		for lb := lBits; lb != 0; lb &= lb - 1 {
			ch := bits.TrailingZeros32(lb)
			rc := e.rowTot[ch]
			cc := e.colTot[ch]
			var sc float64
			if rc <= 0 || cc <= 0 {
				sc = -1e12
			} else {
				effR := (rc - e.rowPref[ch]) + lcvPrefWeight*e.rowPref[ch]
				effC := (cc - e.colPref[ch]) + lcvPrefWeight*e.colPref[ch]
				sc = math.Log(effR) + math.Log(effC)
			}
			if sc > bestLetterScore {
				bestLetterScore = sc
			}
			if sc > -1e8 {
				sc += e.rng.Float64() * lcvJitter
			}
			if sc > bestScore {
				bestScore = sc
				bestBit = ch + 1
			}
		}
	}

	if hasBlock {
		var sc float64
		if n < 2*e.cfg.MinWordLen+1 {
			rt, rp := e.linearBlockSupport(r, c)
			ct, cp := e.linearBlockSupport(n+c, r)
			if rt <= 0 || ct <= 0 {
				sc = -1e12
			} else {
				effR := float64(rt-rp) + lcvPrefWeight*float64(rp)
				effC := float64(ct-cp) + lcvPrefWeight*float64(cp)
				sc = math.Log(effR) + math.Log(effC) - lcvLinearOffset
			}
		} else if bestLetterScore < -1e15 {
			sc = 0
		} else {
			sc = bestLetterScore - lcvBlockPenalty
		}

		rowDefB := bits.OnesCount32(e.lines[r].blockDefinite)
		colDefB := bits.OnesCount32(e.lines[n+c].blockDefinite)
		rowNeedsB := int(e.lines[r].minBlocks) > rowDefB
		colNeedsB := int(e.lines[n+c].minBlocks) > colDefB
		if rowNeedsB && colNeedsB {
			sc += sharedBlockBoost
		} else if rowNeedsB || colNeedsB {
			sc += singleBlockBoost
		}
		if e.maxBlocks-e.defBlocks <= 2 {
			sc -= budgetBrakePen
		}
		if sc > -1e8 {
			sc += e.rng.Float64() * lcvJitter
		}
		if sc > bestScore {
			bestBit = 0
		}
	}

	return bestBit
}

func (e *SlabEngine) verifyAndYieldLeaf(yield func([][]rune) bool) bool {
	n := e.n
	if e.defBlocks > e.maxBlocks || e.isDivided() {
		return true
	}

	rows := make([][]rune, n)
	for r := range n {
		row := make([]rune, n)
		for c := range n {
			ch, ok := e.cellMask[r][c].SingleRune()
			if !ok {
				return true
			}
			row[c] = ch
		}
		rows[r] = row
	}

	// Enforce row[i] != col[i] and verify no all-block lines.
	for i := range n {
		same := true
		rowBlk, colBlk := 0, 0
		for j := range n {
			if rows[i][j] != rows[j][i] {
				same = false
			}
			if rows[i][j] == BlockedRune {
				rowBlk++
			}
			if rows[j][i] == BlockedRune {
				colBlk++
			}
		}
		if same || rowBlk == n || colBlk == n {
			return true
		}
	}

	// Deduplicate across Luby restarts.
	buf := make([]byte, 0, n*(n+1))
	for r := range n {
		for c := range n {
			buf = append(buf, byte(rows[r][c]))
		}
		buf = append(buf, '\n')
	}
	key := string(buf)
	if _, dup := e.seen[key]; dup {
		return true
	}
	e.seen[key] = struct{}{}
	e.restartConflicts = 0

	if !yield(rows) {
		e.stoppedByCaller = true
		return false
	}
	return true
}

func (e *SlabEngine) recordConflict() bool {
	e.restartConflicts++
	if e.conflictLimit > 0 && e.restartConflicts >= e.conflictLimit {
		e.hitRestartLimit = true
		return true
	}
	return false
}

// search performs tight-line snapping and 2-way cell branching on the bump-slab trail.
// The right branch (cell != v) loops iteratively inside the current trail frame so
// dom/wdeg can immediately re-select newly constrained variables while unwinding in O(1).
func (e *SlabEngine) search(ctx context.Context, yield func([][]rune) bool) bool {
	outerMark := e.mark()
	defer e.undo(outerMark)

	for {
		e.nodes++
		if (e.nodes&63) == 0 && ctx.Err() != nil {
			return false
		}
		if e.stoppedByCaller || e.hitRestartLimit {
			return false
		}

		// Snap tight pattern-fixed lines (2 <= maxPoss <= tightSlotMax) directly to words.
		if tl, tsid := e.findTightSlot(); tl != -1 {
			return e.snapTightSlot(ctx, tl, tsid, yield)
		}

		r, c := e.selectCell()
		if r == -1 {
			return e.verifyAndYieldLeaf(yield)
		}

		bestBit := e.pickBestCellBit(r, c)
		bitMask := CharMask(1) << uint(bestBit)

		// Left branch: cell(r, c) = bestBit.
		m := e.mark()
		if e.shrinkCell(r, c, bitMask) && e.propagate() {
			e.search(ctx, yield)
			e.undo(m)
			if e.stoppedByCaller || e.hitRestartLimit || ctx.Err() != nil {
				return false
			}
		} else {
			e.undo(m)
			if e.recordConflict() {
				return false
			}
		}

		// Right branch (in-place in current frame): cell(r, c) != bestBit.
		rem := e.cellMask[r][c] &^ bitMask
		if !e.shrinkCell(r, c, rem) || !e.propagate() {
			e.recordConflict()
			return false
		}
	}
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

// Solve yields unique valid grids via onGrid until onGrid returns false, ctx is cancelled,
// or the entire search space is exhausted.
func (e *SlabEngine) Solve(ctx context.Context, rng *rand.Rand, onGrid func([][]rune) bool) {
	if e.numSlots == 0 || e.initLines[0].maxPoss == 0 {
		return
	}
	if rng == nil {
		rng = rand.New(rand.NewPCG(0, 0))
	}

	e.rng = rng
	if e.seen == nil {
		e.seen = make(map[string]struct{})
	} else {
		clear(e.seen)
	}
	e.stoppedByCaller = false
	e.nodes = 0
	for i := range e.n {
		e.rowW[i] = 1.0
		e.colW[i] = 1.0
	}

	attempt := 0
	for ctx.Err() == nil && !e.stoppedByCaller {
		attempt++
		e.restartConflicts = 0
		e.conflictLimit = int64(lubyRestartBase * luby(attempt))
		e.hitRestartLimit = false

		e.reset()
		if !e.propagate() {
			return
		}
		e.search(ctx, onGrid)
		if e.stoppedByCaller || ctx.Err() != nil {
			return
		}
		if !e.hitRestartLimit {
			// Entire search space exhausted.
			return
		}
	}
}

// ExactPatternCount returns the initial canonical MaxPossibilities for a single line.
func (e *SlabEngine) ExactPatternCount() int64 {
	if len(e.initLines) == 0 {
		return 0
	}
	return e.initLines[0].maxPoss
}
