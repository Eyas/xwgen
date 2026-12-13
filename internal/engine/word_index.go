package engine

import "math/bits"

// CharMask is a compact 27-bit character mask:
// bit 0 = '`' (block), bits 1..26 = 'a'..'z'.
type CharMask uint32

const (
	BlockedRune    = '`'
	MinChar        = '`'
	MaxChar        = 'z'
	BlockBit       = CharMask(1)
	AllLettersMask = CharMask(0x7fffffe) // bits 1..26
	FullCharMask   = CharMask(0x7ffffff) // bits 0..26
)

func LetterBit(ch int) CharMask {
	return CharMask(1) << uint(ch+1)
}

func (c CharMask) HasBlock() bool      { return c&BlockBit != 0 }
func (c CharMask) HasAnyLetter() bool  { return c&AllLettersMask != 0 }
func (c CharMask) HasAllLetters() bool { return c&AllLettersMask == AllLettersMask }
func (c CharMask) Count() int          { return bits.OnesCount32(uint32(c)) }

func (c CharMask) SingleRune() (rune, bool) {
	if c == 0 || c&(c-1) != 0 {
		return 0, false
	}
	return rune(MinChar + bits.TrailingZeros32(uint32(c))), true
}

// LenBucket holds all words of a single length along with a contiguous inverted bitset index.
type LenBucket struct {
	Length         int
	Words          []string
	GlobalIDs      []uint32
	NumPref        int // localID < NumPref are preferred; >= NumPref are obscure
	Count          int
	NumChunks      int
	FullPrefChunks int
	PrefTailMask   uint64

	// CharMask[pos][ch] is a slice of NumChunks uint64s; bit w is 1 iff Words[w][pos] == 'a'+ch.
	CharMask   [][26][]uint64
	PosLetters []CharMask // union of letters present at each position across all words in bucket
	AllMask    []uint64

	// Flat contiguous backing array for CharMask to keep lookups L1/L2 cache-friendly.
	backing []uint64
}

// WordIndex is an immutable bitset-indexed dictionary across word lengths [MinLen..MaxLen].
type WordIndex struct {
	MinLen     int
	MaxLen     int
	TotalWords int
	Buckets    []LenBucket // indexed by length (0..MaxLen)
}

// NewWordIndex deduplicates and indexes preferred and obscure words within [minLen..maxLen],
// excluding any words in excluded. Preferred words take precedence over obscure words.
func NewWordIndex(preferred, obscure, excluded []string, minLen, maxLen int) *WordIndex {
	if minLen <= 0 {
		minLen = 3
	}
	if maxLen < minLen {
		return &WordIndex{MinLen: minLen, MaxLen: max(maxLen, 0), Buckets: make([]LenBucket, max(maxLen, 0)+1)}
	}

	excl := make(map[string]struct{}, len(excluded))
	for _, w := range excluded {
		excl[w] = struct{}{}
	}

	seen := make(map[string]struct{}, len(preferred)+len(obscure))
	prefByLen := make([][]string, maxLen+1)
	obscByLen := make([][]string, maxLen+1)

	addWords := func(src []string, dst [][]string) {
		for _, w := range src {
			l := len(w)
			if l < minLen || l > maxLen {
				continue
			}
			if _, skip := excl[w]; skip {
				continue
			}
			if _, dup := seen[w]; dup {
				continue
			}
			valid := true
			for i := range l {
				if w[i] < 'a' || w[i] > 'z' {
					valid = false
					break
				}
			}
			if !valid {
				continue
			}
			seen[w] = struct{}{}
			dst[l] = append(dst[l], w)
		}
	}

	addWords(preferred, prefByLen)
	addWords(obscure, obscByLen)

	idx := &WordIndex{
		MinLen:  minLen,
		MaxLen:  maxLen,
		Buckets: make([]LenBucket, maxLen+1),
	}

	var globalID uint32
	for l := minLen; l <= maxLen; l++ {
		np := len(prefByLen[l])
		no := len(obscByLen[l])
		cnt := np + no
		if cnt == 0 {
			idx.Buckets[l] = LenBucket{Length: l}
			continue
		}

		words := make([]string, cnt)
		copy(words, prefByLen[l])
		copy(words[np:], obscByLen[l])

		gids := make([]uint32, cnt)
		for i := range words {
			gids[i] = globalID
			globalID++
		}

		numChunks := (cnt + 63) / 64
		backing := make([]uint64, l*26*numChunks)
		charMask := make([][26][]uint64, l)
		off := 0
		for pos := range l {
			for ch := range 26 {
				charMask[pos][ch] = backing[off : off+numChunks]
				off += numChunks
			}
		}

		posLetters := make([]CharMask, l)
		for wIdx, w := range words {
			chunk := wIdx >> 6
			bit := uint64(1) << uint(wIdx&63)
			for pos := range l {
				ch := int(w[pos] - 'a')
				charMask[pos][ch][chunk] |= bit
				posLetters[pos] |= CharMask(1) << uint(ch+1)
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

		fullPrefChunks := np >> 6
		var prefTailMask uint64
		if remP := np & 63; remP > 0 {
			prefTailMask = (uint64(1) << uint(remP)) - 1
		}

		idx.Buckets[l] = LenBucket{
			Length:         l,
			Words:          words,
			GlobalIDs:      gids,
			NumPref:        np,
			Count:          cnt,
			NumChunks:      numChunks,
			FullPrefChunks: fullPrefChunks,
			PrefTailMask:   prefTailMask,
			CharMask:       charMask,
			PosLetters:     posLetters,
			AllMask:        allMask,
			backing:        backing,
		}
	}
	idx.TotalWords = int(globalID)
	return idx
}
