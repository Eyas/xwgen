package primitives

import (
	"fmt"
	"iter"
	"math"
	"math/bits"
	"slices"
	"strings"
)

const kBlocked = '`'

// ChoiceStep represents a single choice in deciding what a given line in a puzzle should be,
// dividing the set of possible lines into two sets that can be iterated over.
type ChoiceStep struct {
	Choice    PossibleLines
	Remaining PossibleLines
}

type sealed = any

// PossibleLines represents an immutable set of possible lines in our puzzle.
// A 'Line' is a string of values in the puzzle's boxes representing an entire line from start to end.
// It can include characters ('a'..'z') and blocked cells ('`').
type PossibleLines interface {
	sealed // This interface is not meant to be implemented by anything other than the types below.

	// NumLetters returns the length of a line.
	NumLetters() int

	// MaxPossibilities returns an upper bound on the number of possible lines.
	//
	// This can be lower since some lines might include repeated words, etc.
	MaxPossibilities() int64

	// PrefPossibilities returns an upper bound on the number of possible lines composed
	// exclusively of preferred words.
	PrefPossibilities() int64

	// MinBlocks returns the minimum number of blocked cells present in any line in this set.
	MinBlocks() int

	// FilterMaxBlocks filters the set to lines containing at most maxBlocks blocked cells.
	FilterMaxBlocks(maxBlocks int) PossibleLines

	// CharsAt adds the characters that can appear at a given index to the given set.
	CharsAt(accumulate *CharSet, index int)

	// CharCountsAt accumulates the weighted support counts for each character ('`'.. 'z',
	// indexed 0..26) at the given index into counts (all lines) and prefCounts (preferred-only lines).
	CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int)

	// DefinitelyBlockedAt returns true if the line is definitely blocked at the given index.
	DefinitelyBlockedAt(index int) bool

	// DefiniteWords returns a list of words that are definitely present in the line.
	//
	// i.e., these words are guaranteed to appear in the line.
	DefiniteWords() []string

	// FilterAny filters the set of possible lines to only include those that contain any
	// character in constraint at the given index.
	FilterAny(constraint *CharSet, index int) PossibleLines

	// Filter filters the set of possible lines to only include those that contain the given
	// character at the given index.
	Filter(constraint rune, index int) PossibleLines

	// RemoveWordOptions strips the possible lines to no longer include a given set of words.
	RemoveWordOptions(word []string) PossibleLines

	// Iterate returns a sequence of all possible lines.
	Iterate() iter.Seq[ConcreteLine]

	// FirstOrNull returns the first possible line, or nil if there are no possible lines.
	FirstOrNull() *ConcreteLine

	// MakeChoice returns a choice step that divides the set of possible lines into two sets that
	// can be iterated over.
	//
	// Ideally, MakeChoice will return two groups that are roughly equal in size.
	MakeChoice() ChoiceStep

	String() string
}

func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// ============================================================================
// Per-operation DAG memoization helpers
// ============================================================================

type nodeIndexKey struct {
	index int
	node  PossibleLines
}

type nodeBudgetKey struct {
	maxBlocks int
	node      PossibleLines
}

type charCountsResult struct {
	counts     [27]int64
	prefCounts [27]int64
}

const inlineMemoCap = 24

type nodeEntry struct {
	key PossibleLines
	val PossibleLines
}

// nodeMemo is a stack-friendly per-operation memo table keyed by PossibleLines
// pointer identity. It avoids heap allocations for typical DAGs (<= 24 unique
// shared nodes) and spills seamlessly to a Go map for larger graphs.
type nodeMemo struct {
	n           int
	useOverflow bool
	entries     [inlineMemoCap]nodeEntry
	overflow    map[PossibleLines]PossibleLines
}

func (m *nodeMemo) reset() {
	if m.useOverflow {
		clear(m.overflow)
		m.useOverflow = false
	}
	if m.n > 0 {
		clear(m.entries[:m.n])
		m.n = 0
	}
}

func (m *nodeMemo) get(key PossibleLines) (PossibleLines, bool) {
	if m.useOverflow {
		v, ok := m.overflow[key]
		return v, ok
	}
	for i := range m.n {
		if m.entries[i].key == key {
			return m.entries[i].val, true
		}
	}
	return nil, false
}

func (m *nodeMemo) put(key, val PossibleLines) {
	if m.useOverflow {
		m.overflow[key] = val
		return
	}
	if m.n < len(m.entries) {
		m.entries[m.n] = nodeEntry{key: key, val: val}
		m.n++
		return
	}
	if m.overflow == nil {
		m.overflow = make(map[PossibleLines]PossibleLines, inlineMemoCap*2)
	}
	for i := range m.n {
		m.overflow[m.entries[i].key] = m.entries[i].val
	}
	m.overflow[key] = val
	m.useOverflow = true
}

type nodeIndexEntry struct {
	key nodeIndexKey
	val PossibleLines
}

type nodeIndexMemo struct {
	n           int
	useOverflow bool
	entries     [inlineMemoCap]nodeIndexEntry
	overflow    map[nodeIndexKey]PossibleLines
}

func (m *nodeIndexMemo) reset() {
	if m.useOverflow {
		clear(m.overflow)
		m.useOverflow = false
	}
	if m.n > 0 {
		clear(m.entries[:m.n])
		m.n = 0
	}
}

func (m *nodeIndexMemo) get(key nodeIndexKey) (PossibleLines, bool) {
	if m.useOverflow {
		v, ok := m.overflow[key]
		return v, ok
	}
	for i := range m.n {
		if m.entries[i].key.index == key.index && m.entries[i].key.node == key.node {
			return m.entries[i].val, true
		}
	}
	return nil, false
}

func (m *nodeIndexMemo) put(key nodeIndexKey, val PossibleLines) {
	if m.useOverflow {
		m.overflow[key] = val
		return
	}
	if m.n < len(m.entries) {
		m.entries[m.n] = nodeIndexEntry{key: key, val: val}
		m.n++
		return
	}
	if m.overflow == nil {
		m.overflow = make(map[nodeIndexKey]PossibleLines, inlineMemoCap*2)
	}
	for i := range m.n {
		m.overflow[m.entries[i].key] = m.entries[i].val
	}
	m.overflow[key] = val
	m.useOverflow = true
}

type nodeBudgetEntry struct {
	key nodeBudgetKey
	val PossibleLines
}

type nodeBudgetMemo struct {
	n           int
	useOverflow bool
	entries     [inlineMemoCap]nodeBudgetEntry
	overflow    map[nodeBudgetKey]PossibleLines
}

func (m *nodeBudgetMemo) reset() {
	if m.useOverflow {
		clear(m.overflow)
		m.useOverflow = false
	}
	if m.n > 0 {
		clear(m.entries[:m.n])
		m.n = 0
	}
}

func (m *nodeBudgetMemo) get(key nodeBudgetKey) (PossibleLines, bool) {
	if m.useOverflow {
		v, ok := m.overflow[key]
		return v, ok
	}
	for i := range m.n {
		if m.entries[i].key.maxBlocks == key.maxBlocks && m.entries[i].key.node == key.node {
			return m.entries[i].val, true
		}
	}
	return nil, false
}

func (m *nodeBudgetMemo) put(key nodeBudgetKey, val PossibleLines) {
	if m.useOverflow {
		m.overflow[key] = val
		return
	}
	if m.n < len(m.entries) {
		m.entries[m.n] = nodeBudgetEntry{key: key, val: val}
		m.n++
		return
	}
	if m.overflow == nil {
		m.overflow = make(map[nodeBudgetKey]PossibleLines, inlineMemoCap*2)
	}
	for i := range m.n {
		m.overflow[m.entries[i].key] = m.entries[i].val
	}
	m.overflow[key] = val
	m.useOverflow = true
}

type nodeIndexVisited struct {
	n           int
	useOverflow bool
	entries     [inlineMemoCap]nodeIndexKey
	overflow    map[nodeIndexKey]struct{}
}

func (v *nodeIndexVisited) reset() {
	if v.useOverflow {
		clear(v.overflow)
		v.useOverflow = false
	}
	if v.n > 0 {
		clear(v.entries[:v.n])
		v.n = 0
	}
}

func (v *nodeIndexVisited) seenOrAdd(key nodeIndexKey) bool {
	if v.useOverflow {
		if _, ok := v.overflow[key]; ok {
			return true
		}
		v.overflow[key] = struct{}{}
		return false
	}
	for i := range v.n {
		if v.entries[i].index == key.index && v.entries[i].node == key.node {
			return true
		}
	}
	if v.n < len(v.entries) {
		v.entries[v.n] = key
		v.n++
		return false
	}
	if v.overflow == nil {
		v.overflow = make(map[nodeIndexKey]struct{}, inlineMemoCap*2)
	}
	for i := range v.n {
		v.overflow[v.entries[i]] = struct{}{}
	}
	v.overflow[key] = struct{}{}
	v.useOverflow = true
	return false
}

func isLeaf(p PossibleLines) bool {
	switch p.(type) {
	case *Impossible, *Definite, *Words:
		return true
	default:
		return false
	}
}

func isLeafOrCompound(p PossibleLines) bool {
	switch p.(type) {
	case *Impossible, *Definite, *Words, *Compound:
		return true
	default:
		return false
	}
}

func shouldMemoBlockBetween(b *BlockBetween) bool {
	return !isLeafOrCompound(b.first) || !isLeafOrCompound(b.second)
}

func addCharCounts(counts, prefCounts *[27]int64, res *charCountsResult) {
	if res == nil {
		return
	}
	for i := range 27 {
		if res.counts[i] > 0 {
			counts[i] = satAdd(counts[i], res.counts[i])
		}
		if res.prefCounts[i] > 0 {
			prefCounts[i] = satAdd(prefCounts[i], res.prefCounts[i])
		}
	}
}

func removeWordOptionsMemo(p PossibleLines, words []string, memo *nodeMemo) PossibleLines {
	switch n := p.(type) {
	case *Compound:
		return n.removeWordOptionsMemo(words, memo)
	case *BlockBetween:
		return n.removeWordOptionsMemo(words, memo)
	case *BlockBefore:
		return n.removeWordOptionsMemo(words, memo)
	case *TrailingBlocks:
		return n.removeWordOptionsMemo(words, memo)
	case *BlockAfter:
		return n.removeWordOptionsMemo(words, memo)
	case *Words:
		return n.removeWordOptionsMemo(words, memo)
	case *Definite:
		return n.RemoveWordOptions(words)
	case *Impossible:
		return n
	default:
		return p.RemoveWordOptions(words)
	}
}

func filterMemo(p PossibleLines, constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	switch n := p.(type) {
	case *Compound:
		return n.filterMemo(constraint, index, memo)
	case *BlockBetween:
		return n.filterMemo(constraint, index, memo)
	case *BlockBefore:
		return n.filterMemo(constraint, index, memo)
	case *TrailingBlocks:
		return n.filterMemo(constraint, index, memo)
	case *BlockAfter:
		return n.filterMemo(constraint, index, memo)
	case *Words:
		return n.filterMemo(constraint, index, memo)
	case *Definite:
		return n.Filter(constraint, index)
	case *Impossible:
		return n
	default:
		return p.Filter(constraint, index)
	}
}

func filterAnyMemo(p PossibleLines, constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	switch n := p.(type) {
	case *Compound:
		return n.filterAnyMemo(constraint, index, memo)
	case *BlockBetween:
		return n.filterAnyMemo(constraint, index, memo)
	case *BlockBefore:
		return n.filterAnyMemo(constraint, index, memo)
	case *TrailingBlocks:
		return n.filterAnyMemo(constraint, index, memo)
	case *BlockAfter:
		return n.filterAnyMemo(constraint, index, memo)
	case *Words:
		return n.filterAnyMemo(constraint, index, memo)
	case *Definite:
		return n.FilterAny(constraint, index)
	case *Impossible:
		return n
	default:
		return p.FilterAny(constraint, index)
	}
}

func filterMaxBlocksMemo(p PossibleLines, maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	switch n := p.(type) {
	case *Compound:
		return n.filterMaxBlocksMemo(maxBlocks, memo)
	case *BlockBetween:
		return n.filterMaxBlocksMemo(maxBlocks, memo)
	case *BlockBefore:
		return n.filterMaxBlocksMemo(maxBlocks, memo)
	case *TrailingBlocks:
		return n.filterMaxBlocksMemo(maxBlocks, memo)
	case *BlockAfter:
		return n.filterMaxBlocksMemo(maxBlocks, memo)
	case *Words:
		return n.FilterMaxBlocks(maxBlocks)
	case *Definite:
		return n.FilterMaxBlocks(maxBlocks)
	case *Impossible:
		return n
	default:
		return p.FilterMaxBlocks(maxBlocks)
	}
}

func charsAtMemo(p PossibleLines, accumulate *CharSet, index int, visited *nodeIndexVisited) {
	switch n := p.(type) {
	case *Compound:
		n.charsAtMemo(accumulate, index, visited)
	case *BlockBetween:
		n.charsAtMemo(accumulate, index, visited)
	case *BlockBefore:
		n.charsAtMemo(accumulate, index, visited)
	case *TrailingBlocks:
		n.charsAtMemo(accumulate, index, visited)
	case *BlockAfter:
		n.charsAtMemo(accumulate, index, visited)
	case *Words:
		n.charsAtMemo(accumulate, index, visited)
	case *Definite:
		n.CharsAt(accumulate, index)
	case *Impossible:
		return
	default:
		p.CharsAt(accumulate, index)
	}
}

func charCountsAtMemo(p PossibleLines, index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	switch n := p.(type) {
	case *Compound:
		return n.charCountsAtMemo(index, memo)
	case *BlockBetween:
		return n.charCountsAtMemo(index, memo)
	case *BlockBefore:
		return n.charCountsAtMemo(index, memo)
	case *TrailingBlocks:
		return n.charCountsAtMemo(index, memo)
	case *BlockAfter:
		return n.charCountsAtMemo(index, memo)
	case *Words:
		return n.charCountsAtMemo(index, memo)
	case *Definite:
		return n.charCountsAtMemo(index, memo)
	case *Impossible:
		return nil
	default:
		res := new(charCountsResult)
		p.CharCountsAt(&res.counts, &res.prefCounts, index)
		return res
	}
}

// WordRemover shares a single pointer-keyed memo table when applying
// RemoveWordOptions with the same excluded word list across multiple
// PossibleLines values that share sub-DAG nodes.
type WordRemover struct {
	words []string
	memo  nodeMemo
}

// NewWordRemover creates a WordRemover for the given excluded words.
func NewWordRemover(words []string) WordRemover {
	return WordRemover{words: words}
}

// Reset reinitializes the WordRemover for a new excluded word list while
// retaining its internal memo storage to avoid repeated allocations.
func (r *WordRemover) Reset(words []string) {
	r.words = words
	r.memo.reset()
}

// Remove removes the configured words from pl, reusing cached results for any
// shared DAG nodes previously processed by this WordRemover.
func (r *WordRemover) Remove(pl PossibleLines) PossibleLines {
	if len(r.words) == 0 {
		return pl
	}
	return removeWordOptionsMemo(pl, r.words, &r.memo)
}

// LineOps holds reusable per-solver memo tables for PossibleLines traversals.
// It is NOT safe for concurrent use; callers should create one per search/request
// so memo storage is reused across operations without any global state.
type LineOps struct {
	indexMemo   nodeIndexMemo
	budgetMemo  nodeBudgetMemo
	visited     nodeIndexVisited
	countsMemo  map[nodeIndexKey]*charCountsResult
	wordRemover WordRemover
}

// Filter applies pl.Filter(constraint, index) using LineOps's reusable memo table.
func (o *LineOps) Filter(pl PossibleLines, constraint rune, index int) PossibleLines {
	if isLeaf(pl) {
		return pl.Filter(constraint, index)
	}
	o.indexMemo.reset()
	return filterMemo(pl, constraint, index, &o.indexMemo)
}

// FilterAny applies pl.FilterAny(constraint, index) using LineOps's reusable memo table.
func (o *LineOps) FilterAny(pl PossibleLines, constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() || isLeaf(pl) {
		return pl.FilterAny(constraint, index)
	}
	o.indexMemo.reset()
	return filterAnyMemo(pl, constraint, index, &o.indexMemo)
}

// FilterMaxBlocks applies pl.FilterMaxBlocks(maxBlocks) using LineOps's reusable memo table.
func (o *LineOps) FilterMaxBlocks(pl PossibleLines, maxBlocks int) PossibleLines {
	if isLeaf(pl) || maxBlocks < pl.MinBlocks() {
		return pl.FilterMaxBlocks(maxBlocks)
	}
	o.budgetMemo.reset()
	return filterMaxBlocksMemo(pl, maxBlocks, &o.budgetMemo)
}

// CharsAt applies pl.CharsAt(accumulate, index) using LineOps's reusable visited table.
func (o *LineOps) CharsAt(pl PossibleLines, accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if isLeaf(pl) {
		pl.CharsAt(accumulate, index)
		return
	}
	if c, ok := pl.(*Compound); ok {
		start := 0
		for start < len(c.possibilities) {
			if accumulate.IsFull() {
				return
			}
			switch n := c.possibilities[start].(type) {
			case *Impossible:
				start++
				continue
			case *Definite:
				n.CharsAt(accumulate, index)
				start++
				continue
			case *Words:
				n.CharsAt(accumulate, index)
				start++
				continue
			}
			break
		}
		if start >= len(c.possibilities) || accumulate.IsFull() {
			return
		}
		o.visited.reset()
		for _, p := range c.possibilities[start:] {
			if accumulate.IsFull() {
				return
			}
			charsAtMemo(p, accumulate, index, &o.visited)
		}
		return
	}
	o.visited.reset()
	charsAtMemo(pl, accumulate, index, &o.visited)
}

// CharCountsAt applies pl.CharCountsAt(counts, prefCounts, index) using LineOps's reusable memo map.
func (o *LineOps) CharCountsAt(pl PossibleLines, counts, prefCounts *[27]int64, index int) {
	if isLeaf(pl) {
		pl.CharCountsAt(counts, prefCounts, index)
		return
	}
	if o.countsMemo == nil {
		o.countsMemo = make(map[nodeIndexKey]*charCountsResult, 32)
	} else {
		clear(o.countsMemo)
	}
	addCharCounts(counts, prefCounts, charCountsAtMemo(pl, index, o.countsMemo))
}

// ResetWordRemover prepares the shared WordRemover for a batch of RemoveWordOptions calls.
func (o *LineOps) ResetWordRemover(words []string) {
	o.wordRemover.Reset(words)
}

// RemoveWordOptions removes the words configured by ResetWordRemover from pl.
func (o *LineOps) RemoveWordOptions(pl PossibleLines) PossibleLines {
	return o.wordRemover.Remove(pl)
}

// ============================================================================
// Impossible
// ============================================================================

// Impossible represents an empty set of possible lines.
type Impossible struct {
	numLetters int
}

var impossibleCache [32]Impossible

func init() {
	for i := range impossibleCache {
		impossibleCache[i] = Impossible{numLetters: i}
	}
}

func MakeImpossible(numLetters int) *Impossible {
	if numLetters >= 0 && numLetters < len(impossibleCache) {
		return &impossibleCache[numLetters]
	}
	return &Impossible{numLetters: numLetters}
}

func isImpossible(p PossibleLines) bool {
	_, ok := p.(*Impossible)
	return ok
}

func (i *Impossible) NumLetters() int                                        { return i.numLetters }
func (i *Impossible) MaxPossibilities() int64                                { return 0 }
func (i *Impossible) PrefPossibilities() int64                               { return 0 }
func (i *Impossible) MinBlocks() int                                         { return 0 }
func (i *Impossible) FilterMaxBlocks(maxBlocks int) PossibleLines            { return i }
func (i *Impossible) CharsAt(accumulate *CharSet, index int)                 {}
func (i *Impossible) CharCountsAt(counts, prefCounts *[27]int64, index int)  {}
func (i *Impossible) DefinitelyBlockedAt(index int) bool                     { return false }
func (i *Impossible) DefiniteWords() []string                                { return nil }
func (i *Impossible) FilterAny(constraint *CharSet, index int) PossibleLines { return i }
func (i *Impossible) Filter(constraint rune, index int) PossibleLines        { return i }
func (i *Impossible) RemoveWordOptions(words []string) PossibleLines         { return i }
func (i *Impossible) Iterate() iter.Seq[ConcreteLine]                        { return func(func(ConcreteLine) bool) {} }
func (i *Impossible) FirstOrNull() *ConcreteLine                             { return nil }
func (i *Impossible) MakeChoice() ChoiceStep                                 { panic("Cannot call MakeChoice on Impossible") }
func (i *Impossible) String() string                                         { return fmt.Sprintf("Impossible(%d)", i.numLetters) }

// ============================================================================
// Words (Bitset-Indexed, Pointer-Free, Immutable)
// ============================================================================

// wordBucket holds an immutable inverted-index bitset representation shared across all
// filtered derivatives of a word list of a single length.
type wordBucket struct {
	words          []string
	wordLen        int
	numPref        int
	numChunks      int
	fullPrefChunks int
	prefTailMask   uint64

	// charMask[pos][ch] is a slice of numChunks uint64 words; bit w is 1 iff words[w][pos] == 'a'+ch.
	charMask [][26][]uint64
	allMask  []uint64

	// wordID maps a word string to its first index in words; dupIDs handles duplicate inputs if any.
	wordID map[string]int
	dupIDs map[string][]int
}

func newWordBucket(allWords []string, numPref int) *wordBucket {
	cnt := len(allWords)
	wordLen := len(allWords[0])
	if numPref < 0 {
		numPref = 0
	} else if numPref > cnt {
		numPref = cnt
	}

	// Copy input words so we never alias or mutate caller backing arrays.
	words := make([]string, cnt)
	copy(words, allWords)

	numChunks := (cnt + 63) / 64
	backing := make([]uint64, wordLen*26*numChunks)
	charMask := make([][26][]uint64, wordLen)
	off := 0
	for pos := range wordLen {
		for ch := range 26 {
			charMask[pos][ch] = backing[off : off+numChunks]
			off += numChunks
		}
	}

	wordID := make(map[string]int, cnt)
	var dupIDs map[string][]int

	for wIdx, w := range words {
		if prev, exists := wordID[w]; exists {
			if dupIDs == nil {
				dupIDs = make(map[string][]int)
			}
			if _, ok := dupIDs[w]; !ok {
				dupIDs[w] = []int{prev}
			}
			dupIDs[w] = append(dupIDs[w], wIdx)
		} else {
			wordID[w] = wIdx
		}

		chunk := wIdx >> 6
		bit := uint64(1) << uint(wIdx&63)
		for pos := range wordLen {
			c := w[pos]
			if c >= 'a' && c <= 'z' {
				charMask[pos][c-'a'][chunk] |= bit
			}
		}
	}

	allMask := make([]uint64, numChunks)
	for i := range numChunks - 1 {
		allMask[i] = ^uint64(0)
	}
	if rem := cnt & 63; rem == 0 {
		allMask[numChunks-1] = ^uint64(0)
	} else {
		allMask[numChunks-1] = (uint64(1) << uint(rem)) - 1
	}

	fullPrefChunks := numPref >> 6
	var prefTailMask uint64
	if rem := numPref & 63; rem > 0 {
		prefTailMask = (uint64(1) << uint(rem)) - 1
	}

	return &wordBucket{
		words:          words,
		wordLen:        wordLen,
		numPref:        numPref,
		numChunks:      numChunks,
		fullPrefChunks: fullPrefChunks,
		prefTailMask:   prefTailMask,
		charMask:       charMask,
		allMask:        allMask,
		wordID:         wordID,
		dupIDs:         dupIDs,
	}
}

func (b *wordBucket) countPref(bs []uint64, firstNZ, lastNZ int) int {
	if b.numPref == 0 || firstNZ < 0 {
		return 0
	}
	prefCnt := 0
	limit := min(lastNZ, b.fullPrefChunks-1)
	for k := firstNZ; k <= limit; k++ {
		prefCnt += bits.OnesCount64(bs[k])
	}
	if b.prefTailMask != 0 && b.fullPrefChunks >= firstNZ && b.fullPrefChunks <= lastNZ {
		prefCnt += bits.OnesCount64(bs[b.fullPrefChunks] & b.prefTailMask)
	}
	return prefCnt
}

// Words represents an immutable set of possible lines filled with any one of a subset of
// fixed-length words, backed by a pointer-free uint64 bitset over a shared wordBucket.
type Words struct {
	bucket    *wordBucket
	bits      []uint64
	inline    [4]uint64 // avoids a separate heap allocation when lastNZ < len(inline)
	count     int
	prefCount int
	firstNZ   int
	lastNZ    int
}

func isASCIILowerWord(w string) bool {
	if len(w) == 0 {
		return false
	}
	for i := 0; i < len(w); i++ {
		if w[i] < 'a' || w[i] > 'z' {
			return false
		}
	}
	return true
}

func MakeWordsFromPreferredAndObscure(preferred, obscure []string, numLetters int) PossibleLines {
	if len(preferred) == 0 && len(obscure) == 0 {
		return MakeImpossible(max(numLetters, 0))
	}
	all := make([]string, 0, len(preferred)+len(obscure))
	wordLen := 0
	for _, w := range preferred {
		if !isASCIILowerWord(w) {
			continue
		}
		if wordLen == 0 {
			wordLen = len(w)
		} else if len(w) != wordLen {
			continue
		}
		all = append(all, w)
	}
	numPref := len(all)
	for _, w := range obscure {
		if !isASCIILowerWord(w) {
			continue
		}
		if wordLen == 0 {
			wordLen = len(w)
		} else if len(w) != wordLen {
			continue
		}
		all = append(all, w)
	}
	if len(all) == 0 {
		return MakeImpossible(max(numLetters, 0))
	}
	if len(all) == 1 {
		return makeDefinite(ConcreteLine{Line: []rune(all[0]), Words: []string{all[0]}}, numPref > 0)
	}
	b := newWordBucket(all, numPref)
	return &Words{
		bucket:    b,
		bits:      b.allMask,
		count:     len(all),
		prefCount: b.numPref,
		firstNZ:   0,
		lastNZ:    b.numChunks - 1,
	}
}

func MakeWords(allWords []string, obscureIdx int, numLetters int) PossibleLines {
	if len(allWords) == 0 {
		return MakeImpossible(max(numLetters, 0))
	}
	if obscureIdx < 0 {
		obscureIdx = 0
	} else if obscureIdx > len(allWords) {
		obscureIdx = len(allWords)
	}
	filtered := make([]string, 0, len(allWords))
	wordLen := 0
	numPref := 0
	for i, w := range allWords {
		if !isASCIILowerWord(w) {
			continue
		}
		if wordLen == 0 {
			wordLen = len(w)
		} else if len(w) != wordLen {
			continue
		}
		filtered = append(filtered, w)
		if i < obscureIdx {
			numPref++
		}
	}
	if len(filtered) == 0 {
		return MakeImpossible(max(numLetters, 0))
	}
	if len(filtered) == 1 {
		return makeDefinite(ConcreteLine{Line: []rune(filtered[0]), Words: []string{filtered[0]}}, numPref > 0)
	}
	b := newWordBucket(filtered, numPref)
	return &Words{
		bucket:    b,
		bits:      b.allMask,
		count:     len(filtered),
		prefCount: b.numPref,
		firstNZ:   0,
		lastNZ:    b.numChunks - 1,
	}
}

func makeWordsFromBuf(b *wordBucket, buf []uint64, count, firstNZ, lastNZ int) PossibleLines {
	if count == 0 {
		return MakeImpossible(b.wordLen)
	}
	if count == 1 {
		idx := (firstNZ << 6) + bits.TrailingZeros64(buf[firstNZ])
		w := b.words[idx]
		return makeDefinite(ConcreteLine{Line: []rune(w), Words: []string{w}}, idx < b.numPref)
	}
	w := &Words{
		bucket:    b,
		count:     count,
		prefCount: b.countPref(buf, firstNZ, lastNZ),
		firstNZ:   firstNZ,
		lastNZ:    lastNZ,
	}
	if lastNZ < len(w.inline) {
		copy(w.inline[firstNZ:lastNZ+1], buf[firstNZ:lastNZ+1])
		w.bits = w.inline[:lastNZ+1]
	} else {
		dst := make([]uint64, lastNZ+1)
		copy(dst[firstNZ:lastNZ+1], buf[firstNZ:lastNZ+1])
		w.bits = dst
	}
	return w
}

func makeWordsFromBitset(b *wordBucket, bs []uint64, count, firstNZ, lastNZ int) PossibleLines {
	if count == 0 {
		return MakeImpossible(b.wordLen)
	}
	if count == 1 {
		idx := (firstNZ << 6) + bits.TrailingZeros64(bs[firstNZ])
		w := b.words[idx]
		return makeDefinite(ConcreteLine{Line: []rune(w), Words: []string{w}}, idx < b.numPref)
	}
	return &Words{
		bucket:    b,
		bits:      bs,
		count:     count,
		prefCount: b.countPref(bs, firstNZ, lastNZ),
		firstNZ:   firstNZ,
		lastNZ:    lastNZ,
	}
}

func (w *Words) NumLetters() int {
	return w.bucket.wordLen
}

func (w *Words) MaxPossibilities() int64 {
	return int64(w.count)
}

func (w *Words) PrefPossibilities() int64 {
	return int64(w.prefCount)
}

func (w *Words) MinBlocks() int {
	return 0
}

func (w *Words) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < 0 {
		return MakeImpossible(w.bucket.wordLen)
	}
	return w
}

func (w *Words) CharsAt(accumulate *CharSet, index int) {
	missing := (allLettersBits &^ accumulate.bits) >> 1
	if missing == 0 {
		return
	}
	if w.count <= 8 {
		words := w.bucket.words
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			wb := w.bits[k]
			base := k << 6
			for wb != 0 {
				tz := bits.TrailingZeros64(wb)
				wb &= wb - 1
				accumulate.addUnchecked(rune(words[base+tz][index]))
			}
		}
		return
	}
	posMasks := &w.bucket.charMask[index]
	for m := missing; m != 0; m &= m - 1 {
		c := bits.TrailingZeros32(m)
		cm := posMasks[c]
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			if w.bits[k]&cm[k] != 0 {
				accumulate.bits |= uint32(1) << uint(c+1)
				break
			}
		}
	}
}

func (w *Words) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if w.count <= 32 {
		words := w.bucket.words
		numPref := w.bucket.numPref
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			wb := w.bits[k]
			base := k << 6
			for wb != 0 {
				tz := bits.TrailingZeros64(wb)
				wb &= wb - 1
				wi := base + tz
				b := int(words[wi][index] - minChar)
				counts[b] = satAdd(counts[b], 1)
				if wi < numPref {
					prefCounts[b] = satAdd(prefCounts[b], 1)
				}
			}
		}
		return
	}

	posMasks := &w.bucket.charMask[index]
	fullPref := w.bucket.fullPrefChunks
	prefTail := w.bucket.prefTailMask
	hasPref := w.prefCount > 0

	for c := range 26 {
		cm := posMasks[c]
		var tot, pref int64
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			v := w.bits[k] & cm[k]
			if v == 0 {
				continue
			}
			ones := int64(bits.OnesCount64(v))
			tot += ones
			if hasPref {
				if k < fullPref {
					pref += ones
				} else if k == fullPref && prefTail != 0 {
					pref += int64(bits.OnesCount64(v & prefTail))
				}
			}
		}
		if tot > 0 {
			counts[c+1] = satAdd(counts[c+1], tot)
			if pref > 0 {
				prefCounts[c+1] = satAdd(prefCounts[c+1], pref)
			}
		}
	}
}

func (w *Words) DefinitelyBlockedAt(index int) bool {
	return false
}

func (w *Words) DefiniteWords() []string {
	return nil
}

func (w *Words) FilterAny(constraint *CharSet, index int) PossibleLines {
	letters := constraint.bits & allLettersBits
	if letters == allLettersBits {
		return w
	}
	if letters == 0 {
		return MakeImpossible(w.bucket.wordLen)
	}

	lBits := letters >> 1
	nAllowed := bits.OnesCount32(lBits)
	if nAllowed == 1 {
		return w.Filter(rune('a'+bits.TrailingZeros32(lBits)), index)
	}

	posMasks := &w.bucket.charMask[index]
	var stackBuf [256]uint64
	var buf []uint64
	if w.lastNZ < len(stackBuf) {
		buf = stackBuf[:w.lastNZ+1]
	} else {
		buf = make([]uint64, w.lastNZ+1)
	}

	count := 0
	newFirst, newLast := -1, -1
	changed := false

	if nAllowed > 13 {
		// Fewer letters dropped than kept: use delta-ANDNOT.
		dropBits := uint32(0x3ffffff) &^ lBits
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			s := w.bits[k]
			if s == 0 {
				buf[k] = 0
				continue
			}
			var drop uint64
			for b := dropBits; b != 0; b &= b - 1 {
				drop |= posMasks[bits.TrailingZeros32(b)][k]
			}
			v := s &^ drop
			buf[k] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = k
				}
				newLast = k
				count += bits.OnesCount64(v)
			}
		}
	} else {
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			s := w.bits[k]
			if s == 0 {
				buf[k] = 0
				continue
			}
			var keep uint64
			for b := lBits; b != 0; b &= b - 1 {
				keep |= posMasks[bits.TrailingZeros32(b)][k]
			}
			v := s & keep
			buf[k] = v
			if v != s {
				changed = true
			}
			if v != 0 {
				if newFirst == -1 {
					newFirst = k
				}
				newLast = k
				count += bits.OnesCount64(v)
			}
		}
	}

	if !changed {
		return w
	}
	return makeWordsFromBuf(w.bucket, buf, count, newFirst, newLast)
}

func (w *Words) Filter(constraint rune, index int) PossibleLines {
	if constraint < 'a' || constraint > 'z' {
		return MakeImpossible(w.bucket.wordLen)
	}
	cm := w.bucket.charMask[index][constraint-'a']
	var stackBuf [256]uint64
	var buf []uint64
	if w.lastNZ < len(stackBuf) {
		buf = stackBuf[:w.lastNZ+1]
	} else {
		buf = make([]uint64, w.lastNZ+1)
	}

	count := 0
	newFirst, newLast := -1, -1
	changed := false

	for k := w.firstNZ; k <= w.lastNZ; k++ {
		s := w.bits[k]
		if s == 0 {
			buf[k] = 0
			continue
		}
		v := s & cm[k]
		buf[k] = v
		if v != s {
			changed = true
		}
		if v != 0 {
			if newFirst == -1 {
				newFirst = k
			}
			newLast = k
			count += bits.OnesCount64(v)
		}
	}

	if !changed {
		return w
	}
	return makeWordsFromBuf(w.bucket, buf, count, newFirst, newLast)
}

func (w *Words) RemoveWordOptions(words []string) PossibleLines {
	var toClear []int
	b := w.bucket
	for _, rem := range words {
		if len(rem) != b.wordLen {
			continue
		}
		id, ok := b.wordID[rem]
		if !ok {
			continue
		}
		if dups := b.dupIDs[rem]; len(dups) > 0 {
			for _, d := range dups {
				ch := d >> 6
				if ch >= w.firstNZ && ch <= w.lastNZ && w.bits[ch]&(uint64(1)<<uint(d&63)) != 0 {
					toClear = append(toClear, d)
				}
			}
		} else {
			ch := id >> 6
			if ch >= w.firstNZ && ch <= w.lastNZ && w.bits[ch]&(uint64(1)<<uint(id&63)) != 0 {
				toClear = append(toClear, id)
			}
		}
	}
	if len(toClear) == 0 {
		return w
	}

	dst := make([]uint64, w.lastNZ+1)
	copy(dst[w.firstNZ:w.lastNZ+1], w.bits[w.firstNZ:w.lastNZ+1])
	cnt := w.count
	for _, id := range toClear {
		chunk := id >> 6
		bit := uint64(1) << uint(id&63)
		if dst[chunk]&bit != 0 {
			dst[chunk] &^= bit
			cnt--
		}
	}
	if cnt == 0 {
		return MakeImpossible(b.wordLen)
	}
	fnz, lnz := w.firstNZ, w.lastNZ
	for fnz <= lnz && dst[fnz] == 0 {
		fnz++
	}
	for lnz >= fnz && dst[lnz] == 0 {
		lnz--
	}
	return makeWordsFromBitset(b, dst[:lnz+1], cnt, fnz, lnz)
}

func (w *Words) FirstOrNull() *ConcreteLine {
	if w.count == 0 || w.firstNZ < 0 {
		return nil
	}
	idx := (w.firstNZ << 6) + bits.TrailingZeros64(w.bits[w.firstNZ])
	s := w.bucket.words[idx]
	return &ConcreteLine{Line: []rune(s), Words: []string{s}}
}

func (w *Words) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		words := w.bucket.words
		for k := w.firstNZ; k <= w.lastNZ; k++ {
			wb := w.bits[k]
			base := k << 6
			for wb != 0 {
				tz := bits.TrailingZeros64(wb)
				wb &= wb - 1
				s := words[base+tz]
				if !yield(ConcreteLine{Line: []rune(s), Words: []string{s}}) {
					return
				}
			}
		}
	}
}

func (w *Words) MakeChoice() ChoiceStep {
	if w.count <= 1 {
		panic("Cannot call MakeChoice on entity with 1 or less options")
	}

	n := len(w.bits)
	left := make([]uint64, n)
	right := make([]uint64, n)
	target := w.count / 2
	lCount, rCount := 0, 0
	lFirst, lLast := -1, -1
	rFirst, rLast := -1, -1

	taken := 0
	for k := w.firstNZ; k <= w.lastNZ; k++ {
		wb := w.bits[k]
		if wb == 0 {
			continue
		}
		if taken >= target {
			right[k] = wb
			if rFirst == -1 {
				rFirst = k
			}
			rLast = k
			rCount += bits.OnesCount64(wb)
			continue
		}
		c := bits.OnesCount64(wb)
		if taken+c <= target {
			left[k] = wb
			if lFirst == -1 {
				lFirst = k
			}
			lLast = k
			lCount += c
			taken += c
		} else {
			need := target - taken
			var lw uint64
			rem := wb
			for range need {
				lsb := rem & -rem
				lw |= lsb
				rem &^= lsb
			}
			left[k] = lw
			if lFirst == -1 {
				lFirst = k
			}
			lLast = k
			lCount += need
			taken += need

			right[k] = rem
			if rFirst == -1 {
				rFirst = k
			}
			rLast = k
			rCount += c - need
		}
	}

	return ChoiceStep{
		Choice:    makeWordsFromBitset(w.bucket, left, lCount, lFirst, lLast),
		Remaining: makeWordsFromBitset(w.bucket, right, rCount, rFirst, rLast),
	}
}

func (w *Words) String() string {
	const limit = 10
	var pref, obsc []string
	words := w.bucket.words
	numPref := w.bucket.numPref
	for k := w.firstNZ; k <= w.lastNZ; k++ {
		wb := w.bits[k]
		base := k << 6
		for wb != 0 {
			tz := bits.TrailingZeros64(wb)
			wb &= wb - 1
			wi := base + tz
			if wi < numPref {
				if len(pref) < limit {
					pref = append(pref, words[wi])
				}
			} else if len(obsc) < limit {
				obsc = append(obsc, words[wi])
			}
		}
	}
	return fmt.Sprintf("Words(%d: pref=%v, obsc=%v)", w.count, pref, obsc)
}

func (w *Words) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	wl := w.bucket.wordLen
	matchLen := false
	for _, rem := range words {
		if len(rem) == wl {
			matchLen = true
			break
		}
	}
	if !matchLen {
		return w
	}
	if res, ok := memo.get(w); ok {
		return res
	}
	res := w.RemoveWordOptions(words)
	memo.put(w, res)
	return res
}

func (w *Words) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	if w.count <= 32 {
		return w.Filter(constraint, index)
	}
	key := nodeIndexKey{index: index, node: w}
	if res, ok := memo.get(key); ok {
		return res
	}
	res := w.Filter(constraint, index)
	memo.put(key, res)
	return res
}

func (w *Words) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if w.count <= 32 {
		return w.FilterAny(constraint, index)
	}
	key := nodeIndexKey{index: index, node: w}
	if res, ok := memo.get(key); ok {
		return res
	}
	res := w.FilterAny(constraint, index)
	memo.put(key, res)
	return res
}

func (w *Words) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	if w.count > 32 {
		if visited.seenOrAdd(nodeIndexKey{index: index, node: w}) {
			return
		}
	}
	w.CharsAt(accumulate, index)
}

func (w *Words) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	key := nodeIndexKey{index: index, node: w}
	if res, ok := memo[key]; ok {
		return res
	}
	res := new(charCountsResult)
	w.CharCountsAt(&res.counts, &res.prefCounts, index)
	memo[key] = res
	return res
}

// ============================================================================
// BlockBefore
// ============================================================================

// BlockBefore represents a set of possible lines that start with a blocked cell,
// followed by a smaller set of possible lines.
type BlockBefore struct {
	lines     PossibleLines
	minBlocks int
}

func MakeBlockBefore(lines PossibleLines) PossibleLines {
	if isImpossible(lines) {
		return MakeImpossible(lines.NumLetters() + 1)
	}
	return &BlockBefore{lines: lines, minBlocks: 1 + lines.MinBlocks()}
}

func (b *BlockBefore) build(newLines PossibleLines) PossibleLines {
	if isImpossible(newLines) {
		return MakeImpossible(b.NumLetters())
	}
	if newLines == b.lines {
		return b
	}
	return &BlockBefore{lines: newLines, minBlocks: 1 + newLines.MinBlocks()}
}

func (b *BlockBefore) NumLetters() int          { return 1 + b.lines.NumLetters() }
func (b *BlockBefore) MaxPossibilities() int64  { return b.lines.MaxPossibilities() }
func (b *BlockBefore) PrefPossibilities() int64 { return b.lines.PrefPossibilities() }
func (b *BlockBefore) MinBlocks() int           { return b.minBlocks }

func (b *BlockBefore) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.FilterMaxBlocks(maxBlocks - 1))
	}
	var memo nodeBudgetMemo
	return b.filterMaxBlocksMemo(maxBlocks, &memo)
}

func (b *BlockBefore) filterMaxBlocksMemo(maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterMaxBlocksMemo(b.lines, maxBlocks-1, memo))
}

func (b *BlockBefore) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index == 0 {
		accumulate.bits |= blockBit
		return
	}
	if isLeaf(b.lines) {
		b.lines.CharsAt(accumulate, index-1)
		return
	}
	var visited nodeIndexVisited
	b.charsAtMemo(accumulate, index, &visited)
}

func (b *BlockBefore) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	if index == 0 {
		accumulate.bits |= blockBit
		return
	}
	charsAtMemo(b.lines, accumulate, index-1, visited)
}

func (b *BlockBefore) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index == 0 {
		counts[0] = satAdd(counts[0], b.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], b.lines.PrefPossibilities())
		return
	}
	if isLeaf(b.lines) {
		b.lines.CharCountsAt(counts, prefCounts, index-1)
		return
	}
	memo := make(map[nodeIndexKey]*charCountsResult)
	addCharCounts(counts, prefCounts, b.charCountsAtMemo(index, memo))
}

func (b *BlockBefore) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	if index == 0 {
		res := new(charCountsResult)
		res.counts[0] = b.lines.MaxPossibilities()
		res.prefCounts[0] = b.lines.PrefPossibilities()
		return res
	}
	return charCountsAtMemo(b.lines, index-1, memo)
}

func (b *BlockBefore) DefinitelyBlockedAt(index int) bool {
	if index == 0 {
		return true
	}
	return b.lines.DefinitelyBlockedAt(index - 1)
}

func (b *BlockBefore) DefiniteWords() []string {
	return b.lines.DefiniteWords()
}

func (b *BlockBefore) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	if index == 0 {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.FilterAny(constraint, index-1))
	}
	var memo nodeIndexMemo
	return b.filterAnyMemo(constraint, index, &memo)
}

func (b *BlockBefore) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	if index == 0 {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterAnyMemo(b.lines, constraint, index-1, memo))
}

func (b *BlockBefore) Filter(constraint rune, index int) PossibleLines {
	if index == 0 {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.Filter(constraint, index-1))
	}
	var memo nodeIndexMemo
	return b.filterMemo(constraint, index, &memo)
}

func (b *BlockBefore) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	if index == 0 {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterMemo(b.lines, constraint, index-1, memo))
}

func (b *BlockBefore) RemoveWordOptions(words []string) PossibleLines {
	if len(words) == 0 {
		return b
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.RemoveWordOptions(words))
	}
	var memo nodeMemo
	return b.removeWordOptionsMemo(words, &memo)
}

func (b *BlockBefore) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	return b.build(removeWordOptionsMemo(b.lines, words, memo))
}

func (b *BlockBefore) FirstOrNull() *ConcreteLine {
	first := b.lines.FirstOrNull()
	if first == nil {
		return nil
	}
	line := make([]rune, 1+len(first.Line))
	line[0] = kBlocked
	copy(line[1:], first.Line)
	return &ConcreteLine{Line: line, Words: slices.Clone(first.Words)}
}

func (b *BlockBefore) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		for l := range b.lines.Iterate() {
			line := make([]rune, 1+len(l.Line))
			line[0] = kBlocked
			copy(line[1:], l.Line)
			if !yield(ConcreteLine{Line: line, Words: slices.Clone(l.Words)}) {
				return
			}
		}
	}
}

func (b *BlockBefore) MakeChoice() ChoiceStep {
	c := b.lines.MakeChoice()
	return ChoiceStep{
		Choice:    MakeBlockBefore(c.Choice),
		Remaining: MakeBlockBefore(c.Remaining),
	}
}

func (b *BlockBefore) String() string {
	return fmt.Sprintf("BlockBefore(%s)", b.lines.String())
}

// ============================================================================
// BlockAfter
// ============================================================================

// BlockAfter represents a set of possible lines that end with a blocked cell,
// preceded by a smaller set of possible lines.
type BlockAfter struct {
	lines     PossibleLines
	minBlocks int
}

func MakeBlockAfter(lines PossibleLines) PossibleLines {
	if isImpossible(lines) {
		return MakeImpossible(lines.NumLetters() + 1)
	}
	return &BlockAfter{lines: lines, minBlocks: 1 + lines.MinBlocks()}
}

func (b *BlockAfter) build(newLines PossibleLines) PossibleLines {
	if isImpossible(newLines) {
		return MakeImpossible(b.NumLetters())
	}
	if newLines == b.lines {
		return b
	}
	return &BlockAfter{lines: newLines, minBlocks: 1 + newLines.MinBlocks()}
}

func (b *BlockAfter) NumLetters() int          { return 1 + b.lines.NumLetters() }
func (b *BlockAfter) MaxPossibilities() int64  { return b.lines.MaxPossibilities() }
func (b *BlockAfter) PrefPossibilities() int64 { return b.lines.PrefPossibilities() }
func (b *BlockAfter) MinBlocks() int           { return b.minBlocks }

func (b *BlockAfter) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.FilterMaxBlocks(maxBlocks - 1))
	}
	var memo nodeBudgetMemo
	return b.filterMaxBlocksMemo(maxBlocks, &memo)
}

func (b *BlockAfter) filterMaxBlocksMemo(maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterMaxBlocksMemo(b.lines, maxBlocks-1, memo))
}

func (b *BlockAfter) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index == b.lines.NumLetters() {
		accumulate.bits |= blockBit
		return
	}
	if isLeaf(b.lines) {
		b.lines.CharsAt(accumulate, index)
		return
	}
	var visited nodeIndexVisited
	b.charsAtMemo(accumulate, index, &visited)
}

func (b *BlockAfter) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	if index == b.lines.NumLetters() {
		accumulate.bits |= blockBit
		return
	}
	charsAtMemo(b.lines, accumulate, index, visited)
}

func (b *BlockAfter) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index == b.lines.NumLetters() {
		counts[0] = satAdd(counts[0], b.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], b.lines.PrefPossibilities())
		return
	}
	if isLeaf(b.lines) {
		b.lines.CharCountsAt(counts, prefCounts, index)
		return
	}
	memo := make(map[nodeIndexKey]*charCountsResult)
	addCharCounts(counts, prefCounts, b.charCountsAtMemo(index, memo))
}

func (b *BlockAfter) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	if index == b.lines.NumLetters() {
		res := new(charCountsResult)
		res.counts[0] = b.lines.MaxPossibilities()
		res.prefCounts[0] = b.lines.PrefPossibilities()
		return res
	}
	return charCountsAtMemo(b.lines, index, memo)
}

func (b *BlockAfter) DefinitelyBlockedAt(index int) bool {
	if index == b.lines.NumLetters() {
		return true
	}
	return b.lines.DefinitelyBlockedAt(index)
}

func (b *BlockAfter) DefiniteWords() []string {
	return b.lines.DefiniteWords()
}

func (b *BlockAfter) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	if index == b.lines.NumLetters() {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.FilterAny(constraint, index))
	}
	var memo nodeIndexMemo
	return b.filterAnyMemo(constraint, index, &memo)
}

func (b *BlockAfter) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	if index == b.lines.NumLetters() {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterAnyMemo(b.lines, constraint, index, memo))
}

func (b *BlockAfter) Filter(constraint rune, index int) PossibleLines {
	if index == b.lines.NumLetters() {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.Filter(constraint, index))
	}
	var memo nodeIndexMemo
	return b.filterMemo(constraint, index, &memo)
}

func (b *BlockAfter) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	if index == b.lines.NumLetters() {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(filterMemo(b.lines, constraint, index, memo))
}

func (b *BlockAfter) RemoveWordOptions(words []string) PossibleLines {
	if len(words) == 0 {
		return b
	}
	if isLeaf(b.lines) {
		return b.build(b.lines.RemoveWordOptions(words))
	}
	var memo nodeMemo
	return b.removeWordOptionsMemo(words, &memo)
}

func (b *BlockAfter) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	return b.build(removeWordOptionsMemo(b.lines, words, memo))
}

func (b *BlockAfter) FirstOrNull() *ConcreteLine {
	first := b.lines.FirstOrNull()
	if first == nil {
		return nil
	}
	line := make([]rune, len(first.Line)+1)
	copy(line, first.Line)
	line[len(first.Line)] = kBlocked
	return &ConcreteLine{Line: line, Words: slices.Clone(first.Words)}
}

func (b *BlockAfter) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		for l := range b.lines.Iterate() {
			line := make([]rune, len(l.Line)+1)
			copy(line, l.Line)
			line[len(l.Line)] = kBlocked
			if !yield(ConcreteLine{Line: line, Words: slices.Clone(l.Words)}) {
				return
			}
		}
	}
}

func (b *BlockAfter) MakeChoice() ChoiceStep {
	c := b.lines.MakeChoice()
	return ChoiceStep{
		Choice:    MakeBlockAfter(c.Choice),
		Remaining: MakeBlockAfter(c.Remaining),
	}
}

func (b *BlockAfter) String() string {
	return fmt.Sprintf("BlockAfter(%s)", b.lines.String())
}

// ============================================================================
// TrailingBlocks (Canonical representation of a line followed by k blocks)
// ============================================================================

// TrailingBlocks represents a set of possible lines followed by `trailing` consecutive blocked cells.
// Used by the canonical right-linear grammar to replace chains of nested BlockAfter nodes.
type TrailingBlocks struct {
	lines     PossibleLines
	trailing  int
	minBlocks int
}

func MakeTrailingBlocks(lines PossibleLines, trailing int) PossibleLines {
	if trailing <= 0 {
		return lines
	}
	if isImpossible(lines) {
		return MakeImpossible(lines.NumLetters() + trailing)
	}
	return &TrailingBlocks{
		lines:     lines,
		trailing:  trailing,
		minBlocks: trailing + lines.MinBlocks(),
	}
}

func (t *TrailingBlocks) build(newLines PossibleLines) PossibleLines {
	if isImpossible(newLines) {
		return MakeImpossible(t.NumLetters())
	}
	if newLines == t.lines {
		return t
	}
	return &TrailingBlocks{
		lines:     newLines,
		trailing:  t.trailing,
		minBlocks: t.trailing + newLines.MinBlocks(),
	}
}

func (t *TrailingBlocks) NumLetters() int          { return t.lines.NumLetters() + t.trailing }
func (t *TrailingBlocks) MaxPossibilities() int64  { return t.lines.MaxPossibilities() }
func (t *TrailingBlocks) PrefPossibilities() int64 { return t.lines.PrefPossibilities() }
func (t *TrailingBlocks) MinBlocks() int           { return t.minBlocks }

func (t *TrailingBlocks) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < t.minBlocks {
		return MakeImpossible(t.NumLetters())
	}
	if isLeaf(t.lines) {
		return t.build(t.lines.FilterMaxBlocks(maxBlocks - t.trailing))
	}
	var memo nodeBudgetMemo
	return t.filterMaxBlocksMemo(maxBlocks, &memo)
}

func (t *TrailingBlocks) filterMaxBlocksMemo(maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	if maxBlocks < t.minBlocks {
		return MakeImpossible(t.NumLetters())
	}
	return t.build(filterMaxBlocksMemo(t.lines, maxBlocks-t.trailing, memo))
}

func (t *TrailingBlocks) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index >= t.lines.NumLetters() {
		accumulate.bits |= blockBit
		return
	}
	if isLeaf(t.lines) {
		t.lines.CharsAt(accumulate, index)
		return
	}
	var visited nodeIndexVisited
	t.charsAtMemo(accumulate, index, &visited)
}

func (t *TrailingBlocks) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	if index >= t.lines.NumLetters() {
		accumulate.bits |= blockBit
		return
	}
	charsAtMemo(t.lines, accumulate, index, visited)
}

func (t *TrailingBlocks) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index >= t.lines.NumLetters() {
		counts[0] = satAdd(counts[0], t.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], t.lines.PrefPossibilities())
		return
	}
	if isLeaf(t.lines) {
		t.lines.CharCountsAt(counts, prefCounts, index)
		return
	}
	memo := make(map[nodeIndexKey]*charCountsResult)
	addCharCounts(counts, prefCounts, t.charCountsAtMemo(index, memo))
}

func (t *TrailingBlocks) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	if index >= t.lines.NumLetters() {
		res := new(charCountsResult)
		res.counts[0] = t.lines.MaxPossibilities()
		res.prefCounts[0] = t.lines.PrefPossibilities()
		return res
	}
	return charCountsAtMemo(t.lines, index, memo)
}

func (t *TrailingBlocks) DefinitelyBlockedAt(index int) bool {
	if index >= t.lines.NumLetters() {
		return true
	}
	return t.lines.DefinitelyBlockedAt(index)
}

func (t *TrailingBlocks) DefiniteWords() []string {
	return t.lines.DefiniteWords()
}

func (t *TrailingBlocks) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() {
		return t
	}
	if index >= t.lines.NumLetters() {
		if constraint.HasBlock() {
			return t
		}
		return MakeImpossible(t.NumLetters())
	}
	if isLeaf(t.lines) {
		return t.build(t.lines.FilterAny(constraint, index))
	}
	var memo nodeIndexMemo
	return t.filterAnyMemo(constraint, index, &memo)
}

func (t *TrailingBlocks) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if constraint.IsFull() {
		return t
	}
	if index >= t.lines.NumLetters() {
		if constraint.HasBlock() {
			return t
		}
		return MakeImpossible(t.NumLetters())
	}
	return t.build(filterAnyMemo(t.lines, constraint, index, memo))
}

func (t *TrailingBlocks) Filter(constraint rune, index int) PossibleLines {
	if index >= t.lines.NumLetters() {
		if constraint == kBlocked {
			return t
		}
		return MakeImpossible(t.NumLetters())
	}
	if isLeaf(t.lines) {
		return t.build(t.lines.Filter(constraint, index))
	}
	var memo nodeIndexMemo
	return t.filterMemo(constraint, index, &memo)
}

func (t *TrailingBlocks) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	if index >= t.lines.NumLetters() {
		if constraint == kBlocked {
			return t
		}
		return MakeImpossible(t.NumLetters())
	}
	return t.build(filterMemo(t.lines, constraint, index, memo))
}

func (t *TrailingBlocks) RemoveWordOptions(words []string) PossibleLines {
	if len(words) == 0 {
		return t
	}
	if isLeaf(t.lines) {
		return t.build(t.lines.RemoveWordOptions(words))
	}
	var memo nodeMemo
	return t.removeWordOptionsMemo(words, &memo)
}

func (t *TrailingBlocks) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	return t.build(removeWordOptionsMemo(t.lines, words, memo))
}

func (t *TrailingBlocks) FirstOrNull() *ConcreteLine {
	first := t.lines.FirstOrNull()
	if first == nil {
		return nil
	}
	line := make([]rune, len(first.Line)+t.trailing)
	copy(line, first.Line)
	for i := len(first.Line); i < len(line); i++ {
		line[i] = kBlocked
	}
	return &ConcreteLine{Line: line, Words: slices.Clone(first.Words)}
}

func (t *TrailingBlocks) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		for l := range t.lines.Iterate() {
			line := make([]rune, len(l.Line)+t.trailing)
			copy(line, l.Line)
			for i := len(l.Line); i < len(line); i++ {
				line[i] = kBlocked
			}
			if !yield(ConcreteLine{Line: line, Words: slices.Clone(l.Words)}) {
				return
			}
		}
	}
}

func (t *TrailingBlocks) MakeChoice() ChoiceStep {
	c := t.lines.MakeChoice()
	return ChoiceStep{
		Choice:    MakeTrailingBlocks(c.Choice, t.trailing),
		Remaining: MakeTrailingBlocks(c.Remaining, t.trailing),
	}
}

func (t *TrailingBlocks) String() string {
	return fmt.Sprintf("TrailingBlocks(%s, %d)", t.lines.String(), t.trailing)
}

// ============================================================================
// BlockBetween
// ============================================================================

// BlockBetween represents a set of possible lines that consist of two smaller sets
// of possible lines separated by a blocked cell.
type BlockBetween struct {
	first     PossibleLines
	second    PossibleLines
	maxPoss   int64
	prefPoss  int64
	minBlocks int
}

func MakeBlockBetween(first, second PossibleLines) PossibleLines {
	if isImpossible(first) || isImpossible(second) {
		return MakeImpossible(first.NumLetters() + second.NumLetters() + 1)
	}
	return &BlockBetween{
		first:     first,
		second:    second,
		maxPoss:   satMul(first.MaxPossibilities(), second.MaxPossibilities()),
		prefPoss:  satMul(first.PrefPossibilities(), second.PrefPossibilities()),
		minBlocks: 1 + first.MinBlocks() + second.MinBlocks(),
	}
}

func (b *BlockBetween) build(first, second PossibleLines) PossibleLines {
	if isImpossible(first) || isImpossible(second) {
		return MakeImpossible(b.NumLetters())
	}
	if first == b.first && second == b.second {
		return b
	}
	return &BlockBetween{
		first:     first,
		second:    second,
		maxPoss:   satMul(first.MaxPossibilities(), second.MaxPossibilities()),
		prefPoss:  satMul(first.PrefPossibilities(), second.PrefPossibilities()),
		minBlocks: 1 + first.MinBlocks() + second.MinBlocks(),
	}
}

func (b *BlockBetween) NumLetters() int          { return 1 + b.first.NumLetters() + b.second.NumLetters() }
func (b *BlockBetween) MaxPossibilities() int64  { return b.maxPoss }
func (b *BlockBetween) PrefPossibilities() int64 { return b.prefPoss }
func (b *BlockBetween) MinBlocks() int           { return b.minBlocks }

func (b *BlockBetween) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	if isLeaf(b.first) && isLeaf(b.second) {
		rem := maxBlocks - 1
		m1 := b.first.MinBlocks()
		m2 := b.second.MinBlocks()
		return b.build(b.first.FilterMaxBlocks(rem-m2), b.second.FilterMaxBlocks(rem-m1))
	}
	var memo nodeBudgetMemo
	return b.filterMaxBlocksMemo(maxBlocks, &memo)
}

func (b *BlockBetween) filterMaxBlocksMemo(maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	if maxBlocks < b.minBlocks {
		return MakeImpossible(b.NumLetters())
	}
	cache := shouldMemoBlockBetween(b)
	var key nodeBudgetKey
	if cache {
		key = nodeBudgetKey{maxBlocks: maxBlocks, node: b}
		if res, ok := memo.get(key); ok {
			return res
		}
	}
	rem := maxBlocks - 1
	m1 := b.first.MinBlocks()
	m2 := b.second.MinBlocks()
	f := filterMaxBlocksMemo(b.first, rem-m2, memo)
	if isImpossible(f) {
		res := MakeImpossible(b.NumLetters())
		if cache {
			memo.put(key, res)
		}
		return res
	}
	s := filterMaxBlocksMemo(b.second, rem-m1, memo)
	res := b.build(f, s)
	if cache {
		memo.put(key, res)
	}
	return res
}

func (b *BlockBetween) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	fl := b.first.NumLetters()
	if index == fl {
		accumulate.bits |= blockBit
		return
	}
	if index < fl {
		if isLeaf(b.first) {
			b.first.CharsAt(accumulate, index)
			return
		}
	} else if isLeaf(b.second) {
		b.second.CharsAt(accumulate, index-fl-1)
		return
	}
	var visited nodeIndexVisited
	b.charsAtMemo(accumulate, index, &visited)
}

func (b *BlockBetween) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	fl := b.first.NumLetters()
	if index == fl {
		accumulate.bits |= blockBit
		return
	}
	if shouldMemoBlockBetween(b) {
		if visited.seenOrAdd(nodeIndexKey{index: index, node: b}) {
			return
		}
	}
	if index < fl {
		charsAtMemo(b.first, accumulate, index, visited)
	} else {
		charsAtMemo(b.second, accumulate, index-fl-1, visited)
	}
}

func (b *BlockBetween) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	fl := b.first.NumLetters()
	if index == fl {
		counts[0] = satAdd(counts[0], b.maxPoss)
		prefCounts[0] = satAdd(prefCounts[0], b.prefPoss)
		return
	}
	if index < fl && isLeaf(b.first) {
		var lc, lp [27]int64
		b.first.CharCountsAt(&lc, &lp, index)
		sMax := b.second.MaxPossibilities()
		sPref := b.second.PrefPossibilities()
		for i := range 27 {
			if lc[i] > 0 {
				counts[i] = satAdd(counts[i], satMul(lc[i], sMax))
			}
			if lp[i] > 0 && sPref > 0 {
				prefCounts[i] = satAdd(prefCounts[i], satMul(lp[i], sPref))
			}
		}
		return
	}
	if index > fl && isLeaf(b.second) {
		var lc, lp [27]int64
		b.second.CharCountsAt(&lc, &lp, index-fl-1)
		fMax := b.first.MaxPossibilities()
		fPref := b.first.PrefPossibilities()
		for i := range 27 {
			if lc[i] > 0 {
				counts[i] = satAdd(counts[i], satMul(lc[i], fMax))
			}
			if lp[i] > 0 && fPref > 0 {
				prefCounts[i] = satAdd(prefCounts[i], satMul(lp[i], fPref))
			}
		}
		return
	}
	memo := make(map[nodeIndexKey]*charCountsResult)
	addCharCounts(counts, prefCounts, b.charCountsAtMemo(index, memo))
}

func (b *BlockBetween) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	fl := b.first.NumLetters()
	if index == fl {
		res := new(charCountsResult)
		res.counts[0] = b.maxPoss
		res.prefCounts[0] = b.prefPoss
		return res
	}
	cache := shouldMemoBlockBetween(b)
	var key nodeIndexKey
	if cache {
		key = nodeIndexKey{index: index, node: b}
		if res, ok := memo[key]; ok {
			return res
		}
	}
	res := new(charCountsResult)
	if index < fl {
		child := charCountsAtMemo(b.first, index, memo)
		if child != nil {
			sMax := b.second.MaxPossibilities()
			sPref := b.second.PrefPossibilities()
			for i := range 27 {
				if child.counts[i] > 0 {
					res.counts[i] = satMul(child.counts[i], sMax)
				}
				if child.prefCounts[i] > 0 && sPref > 0 {
					res.prefCounts[i] = satMul(child.prefCounts[i], sPref)
				}
			}
		}
	} else {
		child := charCountsAtMemo(b.second, index-fl-1, memo)
		if child != nil {
			fMax := b.first.MaxPossibilities()
			fPref := b.first.PrefPossibilities()
			for i := range 27 {
				if child.counts[i] > 0 {
					res.counts[i] = satMul(child.counts[i], fMax)
				}
				if child.prefCounts[i] > 0 && fPref > 0 {
					res.prefCounts[i] = satMul(child.prefCounts[i], fPref)
				}
			}
		}
	}
	if cache {
		memo[key] = res
	}
	return res
}

func (b *BlockBetween) DefinitelyBlockedAt(index int) bool {
	fl := b.first.NumLetters()
	if index == fl {
		return true
	}
	if index < fl {
		return b.first.DefinitelyBlockedAt(index)
	}
	return b.second.DefinitelyBlockedAt(index - fl - 1)
}

func (b *BlockBetween) DefiniteWords() []string {
	first := b.first.DefiniteWords()
	second := b.second.DefiniteWords()
	if len(first) == 0 {
		return second
	}
	if len(second) == 0 {
		return first
	}
	res := make([]string, len(first)+len(second))
	copy(res, first)
	copy(res[len(first):], second)
	return res
}

func (b *BlockBetween) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	fl := b.first.NumLetters()
	if index == fl {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if index < fl {
		if isLeaf(b.first) {
			return b.build(b.first.FilterAny(constraint, index), b.second)
		}
	} else if isLeaf(b.second) {
		return b.build(b.first, b.second.FilterAny(constraint, index-fl-1))
	}
	var memo nodeIndexMemo
	return b.filterAnyMemo(constraint, index, &memo)
}

func (b *BlockBetween) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if constraint.IsFull() {
		return b
	}
	fl := b.first.NumLetters()
	if index == fl {
		if constraint.HasBlock() {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	cache := shouldMemoBlockBetween(b)
	var key nodeIndexKey
	if cache {
		key = nodeIndexKey{index: index, node: b}
		if res, ok := memo.get(key); ok {
			return res
		}
	}
	var res PossibleLines
	if index < fl {
		res = b.build(filterAnyMemo(b.first, constraint, index, memo), b.second)
	} else {
		res = b.build(b.first, filterAnyMemo(b.second, constraint, index-fl-1, memo))
	}
	if cache {
		memo.put(key, res)
	}
	return res
}

func (b *BlockBetween) Filter(constraint rune, index int) PossibleLines {
	fl := b.first.NumLetters()
	if index == fl {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	if index < fl {
		if isLeaf(b.first) {
			return b.build(b.first.Filter(constraint, index), b.second)
		}
	} else if isLeaf(b.second) {
		return b.build(b.first, b.second.Filter(constraint, index-fl-1))
	}
	var memo nodeIndexMemo
	return b.filterMemo(constraint, index, &memo)
}

func (b *BlockBetween) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	fl := b.first.NumLetters()
	if index == fl {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	cache := shouldMemoBlockBetween(b)
	var key nodeIndexKey
	if cache {
		key = nodeIndexKey{index: index, node: b}
		if res, ok := memo.get(key); ok {
			return res
		}
	}
	var res PossibleLines
	if index < fl {
		res = b.build(filterMemo(b.first, constraint, index, memo), b.second)
	} else {
		res = b.build(b.first, filterMemo(b.second, constraint, index-fl-1, memo))
	}
	if cache {
		memo.put(key, res)
	}
	return res
}

func (b *BlockBetween) RemoveWordOptions(words []string) PossibleLines {
	if len(words) == 0 {
		return b
	}
	if isLeaf(b.first) && isLeaf(b.second) {
		return b.build(b.first.RemoveWordOptions(words), b.second.RemoveWordOptions(words))
	}
	var memo nodeMemo
	return b.removeWordOptionsMemo(words, &memo)
}

func (b *BlockBetween) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	cache := shouldMemoBlockBetween(b)
	if cache {
		if res, ok := memo.get(b); ok {
			return res
		}
	}
	f := removeWordOptionsMemo(b.first, words, memo)
	if isImpossible(f) {
		res := MakeImpossible(b.NumLetters())
		if cache {
			memo.put(b, res)
		}
		return res
	}
	s := removeWordOptionsMemo(b.second, words, memo)
	res := b.build(f, s)
	if cache {
		memo.put(b, res)
	}
	return res
}

func (b *BlockBetween) FirstOrNull() *ConcreteLine {
	first := b.first.FirstOrNull()
	second := b.second.FirstOrNull()
	if first == nil || second == nil {
		return nil
	}
	line := make([]rune, len(first.Line)+1+len(second.Line))
	copy(line, first.Line)
	line[len(first.Line)] = kBlocked
	copy(line[len(first.Line)+1:], second.Line)

	words := make([]string, len(first.Words)+len(second.Words))
	copy(words, first.Words)
	copy(words[len(first.Words):], second.Words)

	return &ConcreteLine{Line: line, Words: words}
}

func (b *BlockBetween) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		for first := range b.first.Iterate() {
			for second := range b.second.Iterate() {
				// Allocate fresh slices every iteration to avoid aliasing overwrites.
				line := make([]rune, len(first.Line)+1+len(second.Line))
				copy(line, first.Line)
				line[len(first.Line)] = kBlocked
				copy(line[len(first.Line)+1:], second.Line)

				words := make([]string, len(first.Words)+len(second.Words))
				copy(words, first.Words)
				copy(words[len(first.Words):], second.Words)

				if !yield(ConcreteLine{Line: line, Words: words}) {
					return
				}
			}
		}
	}
}

func (b *BlockBetween) MakeChoice() ChoiceStep {
	if b.first.MaxPossibilities() > 1 {
		c := b.first.MakeChoice()
		return ChoiceStep{
			Choice:    MakeBlockBetween(c.Choice, b.second),
			Remaining: MakeBlockBetween(c.Remaining, b.second),
		}
	}
	c := b.second.MakeChoice()
	return ChoiceStep{
		Choice:    MakeBlockBetween(b.first, c.Choice),
		Remaining: MakeBlockBetween(b.first, c.Remaining),
	}
}

func (b *BlockBetween) String() string {
	return fmt.Sprintf("BlockBetween(%s, %s)", b.first.String(), b.second.String())
}

// ============================================================================
// Compound
// ============================================================================

// Compound represents a union of multiple sets of possible lines.
type Compound struct {
	possibilities []PossibleLines
	inline        [8]PossibleLines // avoids a separate slice allocation when len <= len(inline)
	numLetters    int
	maxPoss       int64
	prefPoss      int64
	minBlocks     int
}

func newCompound(possibilities []PossibleLines, numLetters int) *Compound {
	var maxP, prefP int64
	minB := math.MaxInt
	for _, p := range possibilities {
		maxP = satAdd(maxP, p.MaxPossibilities())
		prefP = satAdd(prefP, p.PrefPossibilities())
		if mb := p.MinBlocks(); mb < minB {
			minB = mb
		}
	}
	if minB == math.MaxInt {
		minB = 0
	}
	c := &Compound{
		numLetters: numLetters,
		maxPoss:    maxP,
		prefPoss:   prefP,
		minBlocks:  minB,
	}
	if len(possibilities) <= len(c.inline) {
		copy(c.inline[:], possibilities)
		c.possibilities = c.inline[:len(possibilities)]
	} else {
		dst := make([]PossibleLines, len(possibilities))
		copy(dst, possibilities)
		c.possibilities = dst
	}
	return c
}

func MakeCompound(possibilities []PossibleLines, numLetters int) PossibleLines {
	if len(possibilities) == 0 {
		return MakeImpossible(numLetters)
	}
	if len(possibilities) == 1 {
		return possibilities[0]
	}
	needsFlatten := false
	for _, p := range possibilities {
		if isImpossible(p) {
			needsFlatten = true
			break
		}
		if _, ok := p.(*Compound); ok {
			needsFlatten = true
			break
		}
	}
	if needsFlatten {
		length := 0
		for _, p := range possibilities {
			if isImpossible(p) {
				continue
			}
			if c, ok := p.(*Compound); ok {
				length += len(c.possibilities)
			} else {
				length++
			}
		}
		if length == 0 {
			return MakeImpossible(numLetters)
		}
		var stackBuf [32]PossibleLines
		var flat []PossibleLines
		if length <= len(stackBuf) {
			flat = stackBuf[:0]
		} else {
			flat = make([]PossibleLines, 0, length)
		}
		for _, p := range possibilities {
			if isImpossible(p) {
				continue
			}
			if c, ok := p.(*Compound); ok {
				flat = append(flat, c.possibilities...)
			} else {
				flat = append(flat, p)
			}
		}
		if len(flat) == 1 {
			return flat[0]
		}
		return newCompound(flat, numLetters)
	}
	return newCompound(possibilities, numLetters)
}

func (c *Compound) NumLetters() int          { return c.numLetters }
func (c *Compound) MaxPossibilities() int64  { return c.maxPoss }
func (c *Compound) PrefPossibilities() int64 { return c.prefPoss }
func (c *Compound) MinBlocks() int           { return c.minBlocks }

func (c *Compound) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if maxBlocks < c.minBlocks {
		return MakeImpossible(c.numLetters)
	}
	var memo nodeBudgetMemo
	return c.filterMaxBlocksMemo(maxBlocks, &memo)
}

func (c *Compound) filterMaxBlocksMemo(maxBlocks int, memo *nodeBudgetMemo) PossibleLines {
	if maxBlocks < c.minBlocks {
		return MakeImpossible(c.numLetters)
	}
	key := nodeBudgetKey{maxBlocks: maxBlocks, node: c}
	if res, ok := memo.get(key); ok {
		return res
	}
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := filterMaxBlocksMemo(p, maxBlocks, memo)
		if !changed {
			if f == p {
				continue
			}
			changed = true
			if len(c.possibilities) <= len(stackBuf) {
				filtered = stackBuf[:i]
			} else {
				filtered = make([]PossibleLines, i, len(c.possibilities))
			}
			copy(filtered, c.possibilities[:i])
		}
		if !isImpossible(f) {
			filtered = append(filtered, f)
		}
	}
	var res PossibleLines
	if !changed {
		res = c
	} else {
		res = MakeCompound(filtered, c.numLetters)
	}
	memo.put(key, res)
	return res
}

func (c *Compound) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	start := 0
	for start < len(c.possibilities) {
		if accumulate.IsFull() {
			return
		}
		switch n := c.possibilities[start].(type) {
		case *Impossible:
			start++
			continue
		case *Definite:
			n.CharsAt(accumulate, index)
			start++
			continue
		case *Words:
			n.CharsAt(accumulate, index)
			start++
			continue
		}
		break
	}
	if start >= len(c.possibilities) || accumulate.IsFull() {
		return
	}
	var visited nodeIndexVisited
	for _, p := range c.possibilities[start:] {
		if accumulate.IsFull() {
			return
		}
		charsAtMemo(p, accumulate, index, &visited)
	}
}

func (c *Compound) charsAtMemo(accumulate *CharSet, index int, visited *nodeIndexVisited) {
	if accumulate.IsFull() {
		return
	}
	if visited.seenOrAdd(nodeIndexKey{index: index, node: c}) {
		return
	}
	for _, p := range c.possibilities {
		if accumulate.IsFull() {
			return
		}
		charsAtMemo(p, accumulate, index, visited)
	}
}

func (c *Compound) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	memo := make(map[nodeIndexKey]*charCountsResult)
	addCharCounts(counts, prefCounts, c.charCountsAtMemo(index, memo))
}

func (c *Compound) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	key := nodeIndexKey{index: index, node: c}
	if res, ok := memo[key]; ok {
		return res
	}
	res := new(charCountsResult)
	for _, p := range c.possibilities {
		child := charCountsAtMemo(p, index, memo)
		if child == nil {
			continue
		}
		for i := range 27 {
			if child.counts[i] > 0 {
				res.counts[i] = satAdd(res.counts[i], child.counts[i])
			}
			if child.prefCounts[i] > 0 {
				res.prefCounts[i] = satAdd(res.prefCounts[i], child.prefCounts[i])
			}
		}
	}
	memo[key] = res
	return res
}

func (c *Compound) DefinitelyBlockedAt(index int) bool {
	for _, p := range c.possibilities {
		if !p.DefinitelyBlockedAt(index) {
			return false
		}
	}
	return true
}

func (c *Compound) DefiniteWords() []string {
	return nil
}

func (c *Compound) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() {
		return c
	}
	var memo nodeIndexMemo
	return c.filterAnyMemo(constraint, index, &memo)
}

func (c *Compound) filterAnyMemo(constraint *CharSet, index int, memo *nodeIndexMemo) PossibleLines {
	if constraint.IsFull() {
		return c
	}
	key := nodeIndexKey{index: index, node: c}
	if res, ok := memo.get(key); ok {
		return res
	}
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := filterAnyMemo(p, constraint, index, memo)
		if !changed {
			if f == p {
				continue
			}
			changed = true
			if len(c.possibilities) <= len(stackBuf) {
				filtered = stackBuf[:i]
			} else {
				filtered = make([]PossibleLines, i, len(c.possibilities))
			}
			copy(filtered, c.possibilities[:i])
		}
		if !isImpossible(f) {
			filtered = append(filtered, f)
		}
	}
	var res PossibleLines
	if !changed {
		res = c
	} else {
		res = MakeCompound(filtered, c.numLetters)
	}
	memo.put(key, res)
	return res
}

func (c *Compound) Filter(constraint rune, index int) PossibleLines {
	var memo nodeIndexMemo
	return c.filterMemo(constraint, index, &memo)
}

func (c *Compound) filterMemo(constraint rune, index int, memo *nodeIndexMemo) PossibleLines {
	key := nodeIndexKey{index: index, node: c}
	if res, ok := memo.get(key); ok {
		return res
	}
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := filterMemo(p, constraint, index, memo)
		if !changed {
			if f == p {
				continue
			}
			changed = true
			if len(c.possibilities) <= len(stackBuf) {
				filtered = stackBuf[:i]
			} else {
				filtered = make([]PossibleLines, i, len(c.possibilities))
			}
			copy(filtered, c.possibilities[:i])
		}
		if !isImpossible(f) {
			filtered = append(filtered, f)
		}
	}
	var res PossibleLines
	if !changed {
		res = c
	} else {
		res = MakeCompound(filtered, c.numLetters)
	}
	memo.put(key, res)
	return res
}

func (c *Compound) RemoveWordOptions(words []string) PossibleLines {
	if len(words) == 0 {
		return c
	}
	var memo nodeMemo
	return c.removeWordOptionsMemo(words, &memo)
}

func (c *Compound) removeWordOptionsMemo(words []string, memo *nodeMemo) PossibleLines {
	if res, ok := memo.get(c); ok {
		return res
	}
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := removeWordOptionsMemo(p, words, memo)
		if !changed {
			if f == p {
				continue
			}
			changed = true
			if len(c.possibilities) <= len(stackBuf) {
				filtered = stackBuf[:i]
			} else {
				filtered = make([]PossibleLines, i, len(c.possibilities))
			}
			copy(filtered, c.possibilities[:i])
		}
		if !isImpossible(f) {
			filtered = append(filtered, f)
		}
	}
	var res PossibleLines
	if !changed {
		res = c
	} else {
		res = MakeCompound(filtered, c.numLetters)
	}
	memo.put(c, res)
	return res
}

func (c *Compound) FirstOrNull() *ConcreteLine {
	for _, p := range c.possibilities {
		if first := p.FirstOrNull(); first != nil {
			return first
		}
	}
	return nil
}

func (c *Compound) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		for _, p := range c.possibilities {
			for l := range p.Iterate() {
				if !yield(l) {
					return
				}
			}
		}
	}
}

func (c *Compound) MakeChoice() ChoiceStep {
	if len(c.possibilities) <= 1 {
		panic("Cannot call MakeChoice on entity with 1 or less options")
	}

	target := c.maxPoss / 2
	var acc int64
	splitIdx := 1
	for i, p := range c.possibilities {
		acc = satAdd(acc, p.MaxPossibilities())
		if acc >= target && i+1 < len(c.possibilities) {
			splitIdx = i + 1
			break
		}
	}

	return ChoiceStep{
		Choice:    MakeCompound(c.possibilities[:splitIdx], c.numLetters),
		Remaining: MakeCompound(c.possibilities[splitIdx:], c.numLetters),
	}
}

func (c *Compound) String() string {
	var parts []string
	for _, p := range c.possibilities {
		parts = append(parts, p.String())
	}
	return fmt.Sprintf("Compound(%s)", strings.Join(parts, ", "))
}

// ============================================================================
// Definite
// ============================================================================

// Definite represents a single concrete line.
type Definite struct {
	line    ConcreteLine
	obscure bool
}

func MakeDefinite(line ConcreteLine) *Definite {
	return &Definite{line: line}
}

func makeDefinite(line ConcreteLine, preferred bool) *Definite {
	return &Definite{line: line, obscure: !preferred}
}

func (d *Definite) NumLetters() int         { return len(d.line.Line) }
func (d *Definite) MaxPossibilities() int64 { return 1 }

func (d *Definite) PrefPossibilities() int64 {
	if d.obscure {
		return 0
	}
	return 1
}

func (d *Definite) MinBlocks() int {
	cnt := 0
	for _, r := range d.line.Line {
		if r == kBlocked {
			cnt++
		}
	}
	return cnt
}

func (d *Definite) FilterMaxBlocks(maxBlocks int) PossibleLines {
	if d.MinBlocks() > maxBlocks {
		return MakeImpossible(len(d.line.Line))
	}
	return d
}

func (d *Definite) CharsAt(accumulate *CharSet, index int) {
	accumulate.addUnchecked(d.line.Line[index])
}

func (d *Definite) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	b := int(d.line.Line[index] - minChar)
	counts[b] = satAdd(counts[b], 1)
	if !d.obscure {
		prefCounts[b] = satAdd(prefCounts[b], 1)
	}
}

func (d *Definite) DefinitelyBlockedAt(index int) bool {
	return d.line.Line[index] == kBlocked
}

func (d *Definite) DefiniteWords() []string {
	return d.line.Words
}

func (d *Definite) FilterAny(constraint *CharSet, index int) PossibleLines {
	if constraint.IsFull() || constraint.Contains(d.line.Line[index]) {
		return d
	}
	return MakeImpossible(len(d.line.Line))
}

func (d *Definite) Filter(constraint rune, index int) PossibleLines {
	if d.line.Line[index] == constraint {
		return d
	}
	return MakeImpossible(len(d.line.Line))
}

func (d *Definite) RemoveWordOptions(words []string) PossibleLines {
	for _, w := range words {
		if slices.Contains(d.line.Words, w) {
			return MakeImpossible(len(d.line.Line))
		}
	}
	return d
}

func (d *Definite) Iterate() iter.Seq[ConcreteLine] {
	return func(yield func(ConcreteLine) bool) {
		yield(d.line)
	}
}

func (d *Definite) FirstOrNull() *ConcreteLine {
	return &d.line
}

func (d *Definite) MakeChoice() ChoiceStep {
	panic("Cannot call MakeChoice on Definite")
}

func (d *Definite) String() string {
	return fmt.Sprintf("Definite(%s)", d.line.String())
}

func (d *Definite) charCountsAtMemo(index int, memo map[nodeIndexKey]*charCountsResult) *charCountsResult {
	res := new(charCountsResult)
	b := int(d.line.Line[index] - minChar)
	res.counts[b] = 1
	if !d.obscure {
		res.prefCounts[b] = 1
	}
	return res
}
