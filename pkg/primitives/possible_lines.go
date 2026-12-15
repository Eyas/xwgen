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

	// FilterCells filters the set of possible lines in a single pass against all cell
	// constraints whose corresponding bit is set in mask (bit i corresponds to cells[i]).
	FilterCells(cells []CharSet, mask uint64) PossibleLines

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
func (i *Impossible) FilterCells(cells []CharSet, mask uint64) PossibleLines { return i }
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

const sparseWordsThreshold = 16

func buildWordsFromKept(b *wordBucket, kept []int) PossibleLines {
	cnt := len(kept)
	if cnt == 0 {
		return MakeImpossible(b.wordLen)
	}
	if cnt == 1 {
		wi := kept[0]
		s := b.words[wi]
		return makeDefinite(ConcreteLine{Line: []rune(s), Words: []string{s}}, wi < b.numPref)
	}
	firstNZ := kept[0] >> 6
	lastNZ := kept[cnt-1] >> 6
	nw := &Words{
		bucket:  b,
		count:   cnt,
		firstNZ: firstNZ,
		lastNZ:  lastNZ,
	}
	var dst []uint64
	if lastNZ < len(nw.inline) {
		dst = nw.inline[:lastNZ+1]
	} else {
		dst = make([]uint64, lastNZ+1)
	}
	prefCount := 0
	numPref := b.numPref
	for _, wi := range kept {
		dst[wi>>6] |= uint64(1) << uint(wi&63)
		if wi < numPref {
			prefCount++
		}
	}
	nw.bits = dst
	nw.prefCount = prefCount
	return nw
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

	if w.count <= sparseWordsThreshold {
		return w.filterAnySparse(letters, index)
	}
	return w.filterAnyDense(lBits, nAllowed, index)
}

func (w *Words) filterAnySparse(letterBits uint32, index int) PossibleLines {
	words := w.bucket.words
	var kept [sparseWordsThreshold]int
	keptCount := 0
	for k := w.firstNZ; k <= w.lastNZ; k++ {
		wb := w.bits[k]
		base := k << 6
		for wb != 0 {
			tz := bits.TrailingZeros64(wb)
			wb &= wb - 1
			wi := base + tz
			if letterBits&(uint32(1)<<uint(words[wi][index]-minChar)) != 0 {
				kept[keptCount] = wi
				keptCount++
			}
		}
	}
	if keptCount == w.count {
		return w
	}
	return buildWordsFromKept(w.bucket, kept[:keptCount])
}

func (w *Words) filterAnyDense(lBits uint32, nAllowed int, index int) PossibleLines {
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
	if w.count <= sparseWordsThreshold {
		return w.filterRuneSparse(byte(constraint), index)
	}
	return w.filterRuneDense(constraint, index)
}

func (w *Words) filterRuneSparse(target byte, index int) PossibleLines {
	words := w.bucket.words
	var kept [sparseWordsThreshold]int
	keptCount := 0
	for k := w.firstNZ; k <= w.lastNZ; k++ {
		wb := w.bits[k]
		base := k << 6
		for wb != 0 {
			tz := bits.TrailingZeros64(wb)
			wb &= wb - 1
			wi := base + tz
			if words[wi][index] == target {
				kept[keptCount] = wi
				keptCount++
			}
		}
	}
	if keptCount == w.count {
		return w
	}
	return buildWordsFromKept(w.bucket, kept[:keptCount])
}

func (w *Words) filterRuneDense(constraint rune, index int) PossibleLines {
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

func (w *Words) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return w
	}
	var activeMask uint64
	for m := mask; m != 0; m &= m - 1 {
		pos := bits.TrailingZeros64(m)
		letters := cells[pos].bits & allLettersBits
		if letters == 0 {
			return MakeImpossible(w.bucket.wordLen)
		}
		if letters != allLettersBits {
			activeMask |= uint64(1) << uint(pos)
		}
	}
	if activeMask == 0 {
		return w
	}
	if w.count <= sparseWordsThreshold {
		return w.filterCellsSparse(cells, activeMask)
	}
	return w.filterCellsDense(cells, activeMask)
}

func (w *Words) filterCellsSparse(cells []CharSet, activeMask uint64) PossibleLines {
	words := w.bucket.words
	var kept [sparseWordsThreshold]int
	keptCount := 0
	for k := w.firstNZ; k <= w.lastNZ; k++ {
		wb := w.bits[k]
		base := k << 6
		for wb != 0 {
			tz := bits.TrailingZeros64(wb)
			wb &= wb - 1
			wi := base + tz
			word := words[wi]
			match := true
			for m := activeMask; m != 0; m &= m - 1 {
				pos := bits.TrailingZeros64(m)
				if cells[pos].bits&(uint32(1)<<uint(word[pos]-minChar)) == 0 {
					match = false
					break
				}
			}
			if match {
				kept[keptCount] = wi
				keptCount++
			}
		}
	}
	if keptCount == w.count {
		return w
	}
	return buildWordsFromKept(w.bucket, kept[:keptCount])
}

func (w *Words) filterCellsDense(cells []CharSet, activeMask uint64) PossibleLines {
	var singleMasks [64][]uint64
	numSingle := 0

	type multiConstraint struct {
		posMasks *[26][]uint64
		bits     uint32
		useDrop  bool
	}
	var multis [64]multiConstraint
	numMulti := 0

	charMask := w.bucket.charMask
	for m := activeMask; m != 0; m &= m - 1 {
		pos := bits.TrailingZeros64(m)
		lBits := (cells[pos].bits & allLettersBits) >> 1
		if lBits&(lBits-1) == 0 {
			singleMasks[numSingle] = charMask[pos][bits.TrailingZeros32(lBits)]
			numSingle++
		} else {
			nAllowed := bits.OnesCount32(lBits)
			if nAllowed > 13 {
				multis[numMulti] = multiConstraint{
					posMasks: &charMask[pos],
					bits:     uint32(0x3ffffff) &^ lBits,
					useDrop:  true,
				}
			} else {
				multis[numMulti] = multiConstraint{
					posMasks: &charMask[pos],
					bits:     lBits,
					useDrop:  false,
				}
			}
			numMulti++
		}
	}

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
		v := s
		for i := range numSingle {
			v &= singleMasks[i][k]
			if v == 0 {
				break
			}
		}
		if v != 0 {
			for i := range numMulti {
				mc := &multis[i]
				pm := mc.posMasks
				if mc.useDrop {
					var drop uint64
					for b := mc.bits; b != 0; b &= b - 1 {
						drop |= pm[bits.TrailingZeros32(b)][k]
					}
					v &^= drop
				} else {
					var keep uint64
					for b := mc.bits; b != 0; b &= b - 1 {
						keep |= pm[bits.TrailingZeros32(b)][k]
					}
					v &= keep
				}
				if v == 0 {
					break
				}
			}
		}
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
	return b.build(b.lines.FilterMaxBlocks(maxBlocks - 1))
}

func (b *BlockBefore) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index == 0 {
		accumulate.bits |= blockBit
	} else {
		b.lines.CharsAt(accumulate, index-1)
	}
}

func (b *BlockBefore) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index == 0 {
		counts[0] = satAdd(counts[0], b.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], b.lines.PrefPossibilities())
		return
	}
	b.lines.CharCountsAt(counts, prefCounts, index-1)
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
	return b.build(b.lines.FilterAny(constraint, index-1))
}

func (b *BlockBefore) Filter(constraint rune, index int) PossibleLines {
	if index == 0 {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(b.lines.Filter(constraint, index-1))
}

func (b *BlockBefore) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return b
	}
	if mask&1 != 0 && !cells[0].HasBlock() {
		return MakeImpossible(b.NumLetters())
	}
	rem := mask >> 1
	if rem == 0 {
		return b
	}
	return b.build(b.lines.FilterCells(cells[1:], rem))
}

func (b *BlockBefore) RemoveWordOptions(words []string) PossibleLines {
	return b.build(b.lines.RemoveWordOptions(words))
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
	return b.build(b.lines.FilterMaxBlocks(maxBlocks - 1))
}

func (b *BlockAfter) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index == b.lines.NumLetters() {
		accumulate.bits |= blockBit
	} else {
		b.lines.CharsAt(accumulate, index)
	}
}

func (b *BlockAfter) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index == b.lines.NumLetters() {
		counts[0] = satAdd(counts[0], b.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], b.lines.PrefPossibilities())
		return
	}
	b.lines.CharCountsAt(counts, prefCounts, index)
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
	return b.build(b.lines.FilterAny(constraint, index))
}

func (b *BlockAfter) Filter(constraint rune, index int) PossibleLines {
	if index == b.lines.NumLetters() {
		if constraint == kBlocked {
			return b
		}
		return MakeImpossible(b.NumLetters())
	}
	return b.build(b.lines.Filter(constraint, index))
}

func (b *BlockAfter) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return b
	}
	fl := b.lines.NumLetters()
	blockMask := uint64(1) << uint(fl)
	if mask&blockMask != 0 && !cells[fl].HasBlock() {
		return MakeImpossible(b.NumLetters())
	}
	rem := mask &^ blockMask
	if rem == 0 {
		return b
	}
	return b.build(b.lines.FilterCells(cells[:fl], rem))
}

func (b *BlockAfter) RemoveWordOptions(words []string) PossibleLines {
	return b.build(b.lines.RemoveWordOptions(words))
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
	return t.build(t.lines.FilterMaxBlocks(maxBlocks - t.trailing))
}

func (t *TrailingBlocks) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	if index >= t.lines.NumLetters() {
		accumulate.bits |= blockBit
		return
	}
	t.lines.CharsAt(accumulate, index)
}

func (t *TrailingBlocks) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	if index >= t.lines.NumLetters() {
		counts[0] = satAdd(counts[0], t.lines.MaxPossibilities())
		prefCounts[0] = satAdd(prefCounts[0], t.lines.PrefPossibilities())
		return
	}
	t.lines.CharCountsAt(counts, prefCounts, index)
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
	return t.build(t.lines.FilterAny(constraint, index))
}

func (t *TrailingBlocks) Filter(constraint rune, index int) PossibleLines {
	if index >= t.lines.NumLetters() {
		if constraint == kBlocked {
			return t
		}
		return MakeImpossible(t.NumLetters())
	}
	return t.build(t.lines.Filter(constraint, index))
}

func (t *TrailingBlocks) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return t
	}
	fl := t.lines.NumLetters()
	for bm := mask >> uint(fl); bm != 0; bm &= bm - 1 {
		off := bits.TrailingZeros64(bm)
		if off < t.trailing && !cells[fl+off].HasBlock() {
			return MakeImpossible(t.NumLetters())
		}
	}
	rem := mask & ((uint64(1) << uint(fl)) - 1)
	if rem == 0 {
		return t
	}
	return t.build(t.lines.FilterCells(cells[:fl], rem))
}

func (t *TrailingBlocks) RemoveWordOptions(words []string) PossibleLines {
	return t.build(t.lines.RemoveWordOptions(words))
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
	rem := maxBlocks - 1
	m1 := b.first.MinBlocks()
	m2 := b.second.MinBlocks()
	return b.build(b.first.FilterMaxBlocks(rem-m2), b.second.FilterMaxBlocks(rem-m1))
}

func (b *BlockBetween) CharsAt(accumulate *CharSet, index int) {
	if accumulate.IsFull() {
		return
	}
	fl := b.first.NumLetters()
	if index == fl {
		accumulate.bits |= blockBit
	} else if index < fl {
		b.first.CharsAt(accumulate, index)
	} else {
		b.second.CharsAt(accumulate, index-fl-1)
	}
}

func (b *BlockBetween) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	fl := b.first.NumLetters()
	if index == fl {
		counts[0] = satAdd(counts[0], b.maxPoss)
		prefCounts[0] = satAdd(prefCounts[0], b.prefPoss)
		return
	}
	if index < fl {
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
		return b.build(b.first.FilterAny(constraint, index), b.second)
	}
	return b.build(b.first, b.second.FilterAny(constraint, index-fl-1))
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
		return b.build(b.first.Filter(constraint, index), b.second)
	}
	return b.build(b.first, b.second.Filter(constraint, index-fl-1))
}

func (b *BlockBetween) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return b
	}
	fl := b.first.NumLetters()
	midBit := uint64(1) << uint(fl)
	if mask&midBit != 0 && !cells[fl].HasBlock() {
		return MakeImpossible(b.NumLetters())
	}
	firstMask := mask & ((uint64(1) << uint(fl)) - 1)
	secondMask := mask >> uint(fl+1)

	newFirst := b.first
	if firstMask != 0 {
		newFirst = b.first.FilterCells(cells[:fl], firstMask)
		if isImpossible(newFirst) {
			return MakeImpossible(b.NumLetters())
		}
	}
	newSecond := b.second
	if secondMask != 0 {
		newSecond = b.second.FilterCells(cells[fl+1:], secondMask)
	}
	return b.build(newFirst, newSecond)
}

func (b *BlockBetween) RemoveWordOptions(words []string) PossibleLines {
	return b.build(b.first.RemoveWordOptions(words), b.second.RemoveWordOptions(words))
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
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := p.FilterMaxBlocks(maxBlocks)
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
	if !changed {
		return c
	}
	return MakeCompound(filtered, c.numLetters)
}

func (c *Compound) CharsAt(accumulate *CharSet, index int) {
	for _, p := range c.possibilities {
		if accumulate.IsFull() {
			return
		}
		p.CharsAt(accumulate, index)
	}
}

func (c *Compound) CharCountsAt(counts *[27]int64, prefCounts *[27]int64, index int) {
	for _, p := range c.possibilities {
		p.CharCountsAt(counts, prefCounts, index)
	}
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
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := p.FilterAny(constraint, index)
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
	if !changed {
		return c
	}
	return MakeCompound(filtered, c.numLetters)
}

func (c *Compound) Filter(constraint rune, index int) PossibleLines {
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := p.Filter(constraint, index)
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
	if !changed {
		return c
	}
	return MakeCompound(filtered, c.numLetters)
}

func (c *Compound) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	if mask == 0 {
		return c
	}
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := p.FilterCells(cells, mask)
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
	if !changed {
		return c
	}
	return MakeCompound(filtered, c.numLetters)
}

func (c *Compound) RemoveWordOptions(words []string) PossibleLines {
	var stackBuf [32]PossibleLines
	var filtered []PossibleLines
	changed := false
	for i, p := range c.possibilities {
		f := p.RemoveWordOptions(words)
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
	if !changed {
		return c
	}
	return MakeCompound(filtered, c.numLetters)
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

func (d *Definite) FilterCells(cells []CharSet, mask uint64) PossibleLines {
	for m := mask; m != 0; m &= m - 1 {
		idx := bits.TrailingZeros64(m)
		if !(&cells[idx]).Contains(d.line.Line[idx]) {
			return MakeImpossible(len(d.line.Line))
		}
	}
	return d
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
