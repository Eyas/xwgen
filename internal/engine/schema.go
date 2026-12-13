package engine

const (
	// MaxGridSize is the maximum side length supported by SlabEngine's 64-bit line
	// worklist (2*N <= 62) and 512-slot bitsets (at N=31, minLen=3: 435 slots <= 512).
	MaxGridSize = 31

	slotMaskWords = 8 // 8 * 64 = 512 slots max
)

// slotMask is a fixed-width bitset of active/definite slots on a single line.
type slotMask [slotMaskWords]uint64

// SlotSpec describes a single candidate word segment [Start, Start+Len) within a line.
type SlotSpec struct {
	ID    uint16
	Start uint8
	Len   uint8
}

// DAGSchema holds the static O(N^2) segment topology for a line of length LineLen.
// Instead of enumerating O(phi^N) block patterns or recursive ASTs, every valid line
// is factored into at most C(N - minLen + 2, 2) shared word slots (91 at N=15).
type DAGSchema struct {
	LineLen         int
	MinLen          int
	MaxLen          int
	Slots           []SlotSpec
	SlotsStartingAt [][]uint16 // ordered longest-first
	SlotsCovering   [][]uint16 // slots covering each position pos
	SlotsByLen      [][]uint16 // slots of each length l
	MaskWords       int        // number of uint64 words needed for len(Slots)
}

// NewDAGSchema builds the static segment topology for lines of length lineLen.
func NewDAGSchema(idx *WordIndex, lineLen, minLen, maxLen int) *DAGSchema {
	if minLen <= 0 {
		minLen = 3
	}
	if maxLen <= 0 || maxLen > lineLen {
		maxLen = lineLen
	}
	sc := &DAGSchema{
		LineLen:         lineLen,
		MinLen:          minLen,
		MaxLen:          maxLen,
		SlotsStartingAt: make([][]uint16, lineLen),
		SlotsCovering:   make([][]uint16, lineLen),
		SlotsByLen:      make([][]uint16, lineLen+1),
	}
	for s := range lineLen {
		for l := min(maxLen, lineLen-s); l >= minLen; l-- {
			if l >= len(idx.Buckets) || idx.Buckets[l].Count == 0 {
				continue
			}
			id := uint16(len(sc.Slots))
			sc.Slots = append(sc.Slots, SlotSpec{
				ID:    id,
				Start: uint8(s),
				Len:   uint8(l),
			})
			sc.SlotsStartingAt[s] = append(sc.SlotsStartingAt[s], id)
			sc.SlotsByLen[l] = append(sc.SlotsByLen[l], id)
			for c := s; c < s+l; c++ {
				sc.SlotsCovering[c] = append(sc.SlotsCovering[c], id)
			}
		}
	}
	sc.MaskWords = (len(sc.Slots) + 63) / 64
	return sc
}
