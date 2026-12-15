package primitives

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestBugRegression_CompoundRemoveWordOptionsImmutable(t *testing.T) {
	w1 := MakeWordsFromPreferredAndObscure([]string{"cat", "dog"}, nil, 3)
	w2 := MakeWordsFromPreferredAndObscure([]string{"bat", "rat"}, nil, 3)
	w3 := MakeWordsFromPreferredAndObscure([]string{"hat", "mat"}, nil, 3)
	comp := MakeCompound([]PossibleLines{w1, w2, w3}, 3)

	before := collectLineStrings(comp)
	filtered := comp.RemoveWordOptions([]string{"bat"})
	after := collectLineStrings(comp)

	if diff := cmp.Diff(before, after); diff != "" {
		t.Fatalf("Compound.RemoveWordOptions mutated original Compound (-before +after):\n%s", diff)
	}
	wantFiltered := []string{"cat", "dog", "rat", "hat", "mat"}
	if diff := cmp.Diff(wantFiltered, collectLineStrings(filtered)); diff != "" {
		t.Fatalf("Compound.RemoveWordOptions result mismatch (-want +got):\n%s", diff)
	}
}

func TestBugRegression_DefiniteRemoveWordOptionsBlockedLine(t *testing.T) {
	d := MakeDefinite(ConcreteLine{
		Line:  []rune("`cat"),
		Words: []string{"cat"},
	})
	removed := d.RemoveWordOptions([]string{"cat"})
	if !isActuallyImpossible(removed) {
		t.Fatalf("Definite.RemoveWordOptions on blocked line should return Impossible, got %T (%v)", removed, removed)
	}
	kept := d.RemoveWordOptions([]string{"dog"})
	if kept != d {
		t.Fatalf("Definite.RemoveWordOptions for non-matching word should return self")
	}
}

func TestBugRegression_BlockBetweenIterateNoAliasing(t *testing.T) {
	first := MakeBlockAfter(MakeWordsFromPreferredAndObscure([]string{"cat", "dog"}, nil, 3))
	second := MakeBlockBefore(MakeWordsFromPreferredAndObscure([]string{"ax", "by"}, nil, 2))
	bb := MakeBlockBetween(first, second)

	var lines []string
	var words [][]string
	for cl := range bb.Iterate() {
		lines = append(lines, string(cl.Line))
		words = append(words, cl.Words)
	}

	wantLines := []string{"cat```ax", "cat```by", "dog```ax", "dog```by"}
	if diff := cmp.Diff(wantLines, lines); diff != "" {
		t.Fatalf("BlockBetween.Iterate aliased yielded Line slices (-want +got):\n%s", diff)
	}
	wantWords := [][]string{{"cat", "ax"}, {"cat", "by"}, {"dog", "ax"}, {"dog", "by"}}
	if diff := cmp.Diff(wantWords, words); diff != "" {
		t.Fatalf("BlockBetween.Iterate aliased yielded Words slices (-want +got):\n%s", diff)
	}
}

func TestBugRegression_MakeWordsNoCallerMutation(t *testing.T) {
	backing := []string{"cat", "dog", "SENTINEL"}
	preferred := backing[:2]
	obscure := []string{"bat"}

	_ = MakeWordsFromPreferredAndObscure(preferred, obscure, 3)
	if backing[2] != "SENTINEL" {
		t.Fatalf("MakeWordsFromPreferredAndObscure mutated caller backing array: got %q, want %q", backing[2], "SENTINEL")
	}
}

func TestBugRegression_MakeImpossibleLargeLength(t *testing.T) {
	for _, n := range []int{0, 1, 25, 31, 32, 64} {
		imp := MakeImpossible(n)
		if imp.NumLetters() != n || imp.MaxPossibilities() != 0 {
			t.Fatalf("MakeImpossible(%d) = (%d, %d)", n, imp.NumLetters(), imp.MaxPossibilities())
		}
	}
}

func TestTrailingBlocks(t *testing.T) {
	words := MakeWordsFromPreferredAndObscure([]string{"cat", "car"}, []string{"cot"}, 3)
	tb := MakeTrailingBlocks(words, 2)

	if tb.NumLetters() != 5 {
		t.Fatalf("NumLetters = %d, want 5", tb.NumLetters())
	}
	if tb.MaxPossibilities() != 3 || tb.PrefPossibilities() != 2 {
		t.Fatalf("counts = (%d, pref=%d), want (3, 2)", tb.MaxPossibilities(), tb.PrefPossibilities())
	}
	if tb.MinBlocks() != 2 {
		t.Fatalf("MinBlocks = %d, want 2", tb.MinBlocks())
	}
	if !tb.DefinitelyBlockedAt(3) || !tb.DefinitelyBlockedAt(4) || tb.DefinitelyBlockedAt(2) {
		t.Fatalf("DefinitelyBlockedAt mismatch")
	}
	if !isActuallyImpossible(tb.FilterMaxBlocks(1)) {
		t.Fatalf("FilterMaxBlocks(1) should be Impossible")
	}
	if tb.FilterMaxBlocks(2) != tb {
		t.Fatalf("FilterMaxBlocks(2) should return self")
	}

	got := collectLineStrings(tb)
	want := []string{"cat``", "car``", "cot``"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("TrailingBlocks.Iterate mismatch (-want +got):\n%s", diff)
	}

	filtered := tb.Filter('a', 1)
	if diff := cmp.Diff([]string{"cat``", "car``"}, collectLineStrings(filtered)); diff != "" {
		t.Fatalf("TrailingBlocks.Filter('a', 1) mismatch (-want +got):\n%s", diff)
	}
	if !isActuallyImpossible(tb.Filter('a', 3)) {
		t.Fatalf("TrailingBlocks.Filter('a', 3) should be Impossible")
	}
	if tb.Filter(kBlocked, 4) != tb {
		t.Fatalf("TrailingBlocks.Filter(kBlocked, 4) should return self")
	}

	var cs CharSet
	tb.CharsAt(&cs, 4)
	if !cs.HasBlock() || cs.Count() != 1 {
		t.Fatalf("CharsAt(4) = %v, want only block", &cs)
	}

	var cnt, pref [27]int64
	tb.CharCountsAt(&cnt, &pref, 1)
	if cnt['a'-'`'] != 2 || pref['a'-'`'] != 2 || cnt['o'-'`'] != 1 || pref['o'-'`'] != 0 {
		t.Fatalf("CharCountsAt(1) unexpected: a=(%d,%d) o=(%d,%d)",
			cnt['a'-'`'], pref['a'-'`'], cnt['o'-'`'], pref['o'-'`'])
	}

	choice := tb.MakeChoice()
	combined := append(collectLineStrings(choice.Choice), collectLineStrings(choice.Remaining)...)
	slices.Sort(combined)
	slices.Sort(want)
	if diff := cmp.Diff(want, combined); diff != "" {
		t.Fatalf("TrailingBlocks.MakeChoice partition mismatch (-want +got):\n%s", diff)
	}
}

func TestDefinite_PreservesObscurePreferenceMetadata(t *testing.T) {
	// Single obscure word constructed directly.
	obsc1 := MakeWordsFromPreferredAndObscure(nil, []string{"cop"}, 3)
	if obsc1.MaxPossibilities() != 1 || obsc1.PrefPossibilities() != 0 {
		t.Fatalf("single obscure MakeWordsFromPreferredAndObscure = (%d, pref=%d), want (1, 0)",
			obsc1.MaxPossibilities(), obsc1.PrefPossibilities())
	}
	obsc2 := MakeWords([]string{"cop"}, 0, 3)
	if obsc2.MaxPossibilities() != 1 || obsc2.PrefPossibilities() != 0 {
		t.Fatalf("single obscure MakeWords = (%d, pref=%d), want (1, 0)",
			obsc2.MaxPossibilities(), obsc2.PrefPossibilities())
	}

	// Mixed Words narrowed down to a single obscure word vs single preferred word.
	mixed := MakeWordsFromPreferredAndObscure([]string{"cat", "car"}, []string{"cop"}, 3)
	narrowObsc := mixed.Filter('p', 2)
	if narrowObsc.PrefPossibilities() != 0 {
		t.Fatalf("filtered obscure Definite PrefPossibilities = %d, want 0", narrowObsc.PrefPossibilities())
	}
	var cnt, pref [27]int64
	narrowObsc.CharCountsAt(&cnt, &pref, 0)
	if cnt['c'-'`'] != 1 || pref['c'-'`'] != 0 {
		t.Fatalf("filtered obscure CharCountsAt(0) = (%d, pref=%d), want (1, 0)", cnt['c'-'`'], pref['c'-'`'])
	}

	narrowPref := mixed.Filter('r', 2)
	if narrowPref.PrefPossibilities() != 1 {
		t.Fatalf("filtered preferred Definite PrefPossibilities = %d, want 1", narrowPref.PrefPossibilities())
	}
	cnt, pref = [27]int64{}, [27]int64{}
	narrowPref.CharCountsAt(&cnt, &pref, 0)
	if cnt['c'-'`'] != 1 || pref['c'-'`'] != 1 {
		t.Fatalf("filtered preferred CharCountsAt(0) = (%d, pref=%d), want (1, 1)", cnt['c'-'`'], pref['c'-'`'])
	}

	// Verify combinators propagate 0 preferred count when an obscure Definite is wrapped.
	bb := MakeBlockBetween(narrowPref, narrowObsc)
	if bb.MaxPossibilities() != 1 || bb.PrefPossibilities() != 0 {
		t.Fatalf("BlockBetween(pref, obsc) = (%d, pref=%d), want (1, 0)", bb.MaxPossibilities(), bb.PrefPossibilities())
	}
	cnt, pref = [27]int64{}, [27]int64{}
	bb.CharCountsAt(&cnt, &pref, 0)
	if cnt['c'-'`'] != 1 || pref['c'-'`'] != 0 {
		t.Fatalf("BlockBetween(pref, obsc).CharCountsAt(0) = (%d, pref=%d), want (1, 0)", cnt['c'-'`'], pref['c'-'`'])
	}
}

func collectLineStrings(pl PossibleLines) []string {
	var out []string
	for cl := range pl.Iterate() {
		out = append(out, string(cl.Line))
	}
	return out
}

func TestBugRegression_MakeWordsFiltersInvalidASCIIAndLength(t *testing.T) {
	// Multi-byte UTF-8 and non-letter ASCII words should be filtered out rather than panicking.
	pl := MakeWordsFromPreferredAndObscure(
		[]string{"éé", "0000", "CATS", "card", "ab"},
		[]string{"ññ", "1234", "dart"},
		4,
	)
	if diff := cmp.Diff([]string{"card", "dart"}, collectLineStrings(pl)); diff != "" {
		t.Fatalf("MakeWordsFromPreferredAndObscure filtered mismatch (-want +got):\n%s", diff)
	}
	if pl.PrefPossibilities() != 1 || pl.MaxPossibilities() != 2 {
		t.Fatalf("counts = (%d, pref=%d), want (2, 1)", pl.MaxPossibilities(), pl.PrefPossibilities())
	}

	// Verify CharsAt and CharCountsAt work safely across all positions.
	for pos := range 4 {
		var cs CharSet
		pl.CharsAt(&cs, pos)
		var cnt, pref [27]int64
		pl.CharCountsAt(&cnt, &pref, pos)
	}

	// Single surviving obscure word in MakeWords preserves obscure metadata.
	singleObsc := MakeWords([]string{"000", "éa", "cat"}, 2, 3)
	if singleObsc.MaxPossibilities() != 1 || singleObsc.PrefPossibilities() != 0 {
		t.Fatalf("single surviving obscure MakeWords = (%d, pref=%d), want (1, 0)",
			singleObsc.MaxPossibilities(), singleObsc.PrefPossibilities())
	}
	for pos := range 3 {
		var cs CharSet
		singleObsc.CharsAt(&cs, pos)
		var cnt, pref [27]int64
		singleObsc.CharCountsAt(&cnt, &pref, pos)
	}

	// All invalid words -> Impossible.
	allInvalid := MakeWordsFromPreferredAndObscure([]string{"éé", "0000"}, []string{"ABCD"}, 4)
	if !isActuallyImpossible(allInvalid) {
		t.Fatalf("expected Impossible when all words are invalid, got %T", allInvalid)
	}
	allInvalidMakeWords := MakeWords([]string{"éé", "0000"}, 1, 4)
	if !isActuallyImpossible(allInvalidMakeWords) {
		t.Fatalf("expected Impossible from MakeWords when all words are invalid, got %T", allInvalidMakeWords)
	}
}
