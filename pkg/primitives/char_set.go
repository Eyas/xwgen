package primitives

import (
	"fmt"
	"math/bits"
	"strings"
)

// CharSet efficiently represents a set of characters using bit manipulation.
// It supports characters from '`' (96) to 'z' (122), total of 27 characters.
// This fits perfectly in a uint32.
type CharSet struct {
	bits uint32
}

const (
	minChar        = '`'                   // 96
	maxChar        = 'z'                   // 122
	numChars       = maxChar - minChar + 1 // 27 characters
	blockBit       = uint32(1)             // bit 0 is '`'
	allLettersBits = uint32(0x7fffffe)     // bits 1..26 are 'a'..'z'
	fullBits       = uint32(0x7ffffff)     // bits 0..26
)

// NewCharSet creates a new optimized character set.
func NewCharSet() *CharSet {
	return &CharSet{}
}

// DefaultCharSet creates the default character set for the generator.
func DefaultCharSet() *CharSet {
	return &CharSet{}
}

// FullCharSet returns a CharSet containing the block character and all letters 'a'..'z'.
func FullCharSet() CharSet {
	return CharSet{bits: fullBits}
}

// CharSetFromBits returns a CharSet initialized from a raw 27-bit mask.
func CharSetFromBits(b uint32) CharSet {
	return CharSet{bits: b & fullBits}
}

// Bits returns the underlying 27-bit mask (bit 0 = '`', bits 1..26 = 'a'..'z').
func (c CharSet) Bits() uint32 {
	return c.bits
}

// Add adds a character to the set.
func (c *CharSet) Add(r rune) error {
	if r < minChar || r > maxChar {
		return fmt.Errorf("character %c is out of range", r)
	}

	bitPos := uint(r - minChar)
	c.bits |= 1 << bitPos
	return nil
}

func (c *CharSet) addUnchecked(r rune) {
	c.bits |= 1 << uint(r-minChar)
}

// Remove removes a character from the set if present.
func (c *CharSet) Remove(r rune) {
	if r < minChar || r > maxChar {
		return
	}
	c.bits &^= 1 << uint(r-minChar)
}

// AddAll adds all characters from another set to this set.
func (c *CharSet) AddAll(other *CharSet) {
	c.bits |= other.bits
}

// Contains checks if a character is in the set.
func (c *CharSet) Contains(r rune) bool {
	if r < minChar || r > maxChar {
		return false
	}
	bitPos := uint(r - minChar)
	return c.bits&(1<<bitPos) != 0
}

// IsEmpty checks if the set contains no characters.
func (c CharSet) IsEmpty() bool {
	return c.bits == 0
}

// IsFull checks if the set is full.
func (c CharSet) IsFull() bool {
	return c.bits == fullBits
}

// HasBlock returns true if the block character '`' is in the set.
func (c CharSet) HasBlock() bool {
	return c.bits&blockBit != 0
}

// HasAnyLetter returns true if at least one letter 'a'..'z' is in the set.
func (c CharSet) HasAnyLetter() bool {
	return c.bits&allLettersBits != 0
}

// HasAllLetters returns true if all 26 letters 'a'..'z' are in the set.
func (c CharSet) HasAllLetters() bool {
	return c.bits&allLettersBits == allLettersBits
}

// SingleRune returns the sole character in the set if Count() == 1.
func (c CharSet) SingleRune() (rune, bool) {
	if c.bits == 0 || c.bits&(c.bits-1) != 0 {
		return 0, false
	}
	return rune(minChar + bits.TrailingZeros32(c.bits)), true
}

// Capacity returns the number of characters that can be added to the set.
func (c *CharSet) Capacity() int {
	return numChars
}

// Count returns the number of characters in the set.
func (c CharSet) Count() int {
	return bits.OnesCount32(c.bits)
}

// Clear removes all characters from the set.
func (c *CharSet) Clear() {
	c.bits = 0
}

// Clone creates a copy of the character set.
func (c *CharSet) Clone() *CharSet {
	return &CharSet{
		bits: c.bits,
	}
}

// ContainsAll checks if the set contains all characters in another set.
func (c *CharSet) ContainsAll(other *CharSet) bool {
	return c.bits&other.bits == other.bits
}

// Intersect performs an intersection with another set.
func (c *CharSet) Intersect(other *CharSet) {
	c.bits &= other.bits
}

// Intersects checks if the set intersects with another set.
func (c CharSet) Intersects(other CharSet) bool {
	return c.bits&other.bits != 0
}

// String returns a string representation of the set.
func (c *CharSet) String() string {
	if c.bits == 0 {
		return "available [] (0/27)"
	}

	var chars []string
	for i := range uint(numChars) {
		if c.bits&(1<<i) != 0 {
			chars = append(chars, fmt.Sprintf("'%c'", rune(minChar+i)))
		}
	}
	return fmt.Sprintf("available [%s] (%d/%d)", strings.Join(chars, ", "), c.Count(), numChars)
}
