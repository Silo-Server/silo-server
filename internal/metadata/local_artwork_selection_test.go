package metadata

import (
	"reflect"
	"testing"
)

// artworkCandidate is a local candidate whose source is its origin file.
func artworkCandidate(tier int, origin string) LocalArtworkCandidate {
	return LocalArtworkCandidate{Source: "file://" + origin + "?v=10-1", Tier: tier, Origin: origin}
}

func knownSlot(candidates ...LocalArtworkCandidate) LocalArtworkSlot {
	return LocalArtworkSlot{Known: true, Candidates: candidates}
}

// libraryOf is a member holding one slot's view; listed names the sources its
// stored observation lists for the slot.
func libraryOf(folderID int, root string, slot ArtworkSlot, view LocalArtworkSlot, listed ...string) selectionMember {
	member := selectionMember{
		folderID: folderID,
		roots:    []string{root},
		view:     LocalArtworkView{},
		listed:   map[ArtworkSlot][]string{},
	}
	if view.Known || len(view.Candidates) > 0 {
		member.view[slot] = view
	}
	if len(listed) > 0 {
		member.listed[slot] = listed
	}
	return member
}

// permutations returns every ordering of members.
func permutations(members []selectionMember) [][]selectionMember {
	if len(members) <= 1 {
		return [][]selectionMember{append([]selectionMember(nil), members...)}
	}
	var out [][]selectionMember
	for i := range members {
		rest := append(append([]selectionMember(nil), members[:i]...), members[i+1:]...)
		for _, tail := range permutations(rest) {
			out = append(out, append([]selectionMember{members[i]}, tail...))
		}
	}
	return out
}

//nolint:funlen // One table of the selector's rules, each a subtest over the same few libraries.
func TestSelectLocalArtwork(t *testing.T) {
	const poster = ArtworkSlotPoster
	aFile, bFile, cFile := "/a/M (2020)/M (2020)-poster.jpg", "/b/M/poster.jpg", "/c/M/poster.jpg"
	a, b, c := artworkCandidate(0, aFile), artworkCandidate(1, bFile), artworkCandidate(1, cFile)

	slotOf := func(current string, locked, provider bool) selectionSlot {
		return selectionSlot{slot: poster, current: current, locked: locked, provider: provider}
	}
	only := func(t *testing.T, got []slotAction) slotAction {
		t.Helper()
		if len(got) != 1 {
			t.Fatalf("actions = %+v, want one", got)
		}
		return got[0]
	}

	// The reduce sees an unordered set: whatever order the members arrive in,
	// the actions are the same.
	t.Run("order of libraries never matters", func(t *testing.T) {
		unknown := LocalArtworkSlot{}
		scenarios := map[string][]selectionMember{
			"two libraries, different tiers": {
				libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, knownSlot(b)),
			},
			"two libraries, same tier": {
				libraryOf(2, "/b", poster, knownSlot(b)), libraryOf(3, "/c", poster, knownSlot(c)),
			},
			"three libraries with one unknown": {
				libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, unknown), libraryOf(3, "/c", poster, knownSlot(c)),
			},
			"three libraries with the current art owned by the unknown one": {
				libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, unknown, b.Source), libraryOf(3, "/c", poster, knownSlot(c)),
			},
			"three libraries, one known empty": {
				libraryOf(1, "/a", poster, knownSlot()), libraryOf(2, "/b", poster, knownSlot(b)), libraryOf(3, "/c", poster, knownSlot(c)),
			},
		}
		currents := []string{"", b.Source, "https://image.example/p.jpg"}
		for name, members := range scenarios {
			for _, current := range currents {
				slot := slotOf(current, false, false)
				want := selectLocalArtwork(selectionInput{members: members, slots: []selectionSlot{slot}})
				for _, ordered := range permutations(members) {
					got := selectLocalArtwork(selectionInput{members: ordered, slots: []selectionSlot{slot}})
					if !reflect.DeepEqual(got, want) {
						t.Errorf("%s, current %q: actions differ by order: %+v vs %+v", name, current, got, want)
					}
				}
			}
		}
	})

	t.Run("same tier: the path decides, not the number of versions", func(t *testing.T) {
		// Both libraries match poster.jpg (tier 1); one holds one version, the
		// other three. Only the origin path breaks the tie.
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(3, "/c", poster, knownSlot(c)), libraryOf(2, "/b", poster, knownSlot(b))},
			slots:   []selectionSlot{slotOf("", false, false)},
		}))
		if got.kind != actionApply || got.winner != b || got.folderID != 2 {
			t.Fatalf("action = %+v, want apply %+v from library 2", got, b)
		}
	})

	t.Run("a lower tier wins over a lower path", func(t *testing.T) {
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(2, "/b", poster, knownSlot(b)), libraryOf(1, "/a", poster, knownSlot(a))},
			slots:   []selectionSlot{slotOf(b.Source, false, false)},
		}))
		if got.kind != actionApply || got.winner != a {
			t.Fatalf("action = %+v, want apply %+v", got, a)
		}
	})

	t.Run("the owner has no view: keep", func(t *testing.T) {
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, LocalArtworkSlot{}, b.Source)},
			slots:   []selectionSlot{slotOf(b.Source, false, false)},
		}))
		if got.kind != actionKeep {
			t.Fatalf("action = %+v, want keep", got)
		}
	})

	t.Run("the owner is found by library root when no observation lists the file", func(t *testing.T) {
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, LocalArtworkSlot{})},
			slots:   []selectionSlot{slotOf(b.Source, false, false)},
		}))
		if got.kind != actionKeep {
			t.Fatalf("action = %+v, want keep for the unknown library whose root holds the file", got)
		}
	})

	t.Run("a locked slot is kept", func(t *testing.T) {
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a))},
			slots:   []selectionSlot{slotOf("file:///elsewhere/poster.jpg?v=1-1", true, false)},
		}))
		if got.kind != actionKeep {
			t.Fatalf("action = %+v, want keep", got)
		}
	})

	t.Run("a current source no member owns gives way", func(t *testing.T) {
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a))},
			slots:   []selectionSlot{slotOf("file:///departed/poster.jpg?v=1-1", false, false)},
		}))
		if got.kind != actionApply || got.winner != a {
			t.Fatalf("action = %+v, want apply %+v", got, a)
		}
	})

	t.Run("no winner", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			slot selectionSlot
			want slotActionKind
		}{
			{"poster keeps its art", selectionSlot{slot: ArtworkSlotPoster, current: b.Source}, actionKeep},
			{"backdrop keeps its art", selectionSlot{slot: ArtworkSlotBackdrop, current: b.Source}, actionKeep},
			{"an episode's still keeps its art", selectionSlot{slot: ArtworkSlotStill, current: b.Source}, actionKeep},
			{"banner holding a local source is removed", selectionSlot{slot: ArtworkSlotBanner, current: "file:///b/M/banner.jpg?v=1-1"}, actionRemove},
			{"logo every library reads as gone is removed", selectionSlot{slot: ArtworkSlotLogo, current: "file:///b/M/logo.png?v=1-1"}, actionRemove},
			{"logo holding an uploaded image is kept", selectionSlot{slot: ArtworkSlotLogo, current: "upload://artwork/logo.png"}, actionKeep},
			{"banner holding an uploaded image is kept", selectionSlot{slot: ArtworkSlotBanner, current: "upload://artwork/banner.jpg"}, actionKeep},
			{"banner holding nothing stays empty", selectionSlot{slot: ArtworkSlotBanner}, actionKeep},
			{"a provider image decides", selectionSlot{slot: ArtworkSlotPoster, current: b.Source, provider: true}, actionFallback},
		} {
			// Both libraries read the slot cleanly and found it empty.
			empty := []selectionMember{
				libraryOf(1, "/a", tc.slot.slot, knownSlot()), libraryOf(2, "/b", tc.slot.slot, knownSlot()),
			}
			got := only(t, selectLocalArtwork(selectionInput{members: empty, slots: []selectionSlot{tc.slot}}))
			if got.kind != tc.want {
				t.Errorf("%s: action = %+v, want kind %d", tc.name, got, tc.want)
			}
		}
	})

	t.Run("the backdrop list is the winning library's, whole", func(t *testing.T) {
		a1, a2, b1 := artworkCandidate(0, "/a/M/M-fanart.jpg"), artworkCandidate(3, "/a/M/extrafanart/1.jpg"), artworkCandidate(1, "/b/M/fanart.jpg")
		got := only(t, selectLocalArtwork(selectionInput{
			members: []selectionMember{
				libraryOf(2, "/b", ArtworkSlotBackdrop, knownSlot(b1)),
				libraryOf(1, "/a", ArtworkSlotBackdrop, knownSlot(a1, a2)),
			},
			slots: []selectionSlot{{slot: ArtworkSlotBackdrop, current: b1.Source}},
		}))
		if got.kind != actionApply || got.winner != a1 || !reflect.DeepEqual(got.list, []LocalArtworkCandidate{a1, a2}) {
			t.Fatalf("action = %+v, want apply with the list [%+v %+v] and no backdrop of library 2", got, a1, a2)
		}
	})

	t.Run("an image URL no observation names belongs to every library", func(t *testing.T) {
		legacy := LocalMetadataURLSource("https://image.example/legacy.jpg")
		slot := []selectionSlot{slotOf(legacy, false, false)}
		oneUnknown := selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, LocalArtworkSlot{})},
			slots:   slot,
		})
		if got := only(t, oneUnknown); got.kind != actionKeep {
			t.Fatalf("with one library unknown: action = %+v, want keep", got)
		}
		allKnown := selectLocalArtwork(selectionInput{
			members: []selectionMember{libraryOf(1, "/a", poster, knownSlot(a)), libraryOf(2, "/b", poster, knownSlot())},
			slots:   slot,
		})
		if got := only(t, allKnown); got.kind != actionApply || got.winner != a {
			t.Fatalf("with every library known: action = %+v, want apply %+v", got, a)
		}
	})
}

func TestMergeObservedView(t *testing.T) {
	stale := artworkCandidate(1, "/a/poster.jpg")
	fresh := artworkCandidate(0, "/a/M-poster.jpg")
	stored := LocalArtworkView{ArtworkSlotPoster: knownSlot(stale), ArtworkSlotLogo: knownSlot()}
	read := LocalArtworkView{
		ArtworkSlotPoster:   knownSlot(fresh),
		ArtworkSlotLogo:     {Known: false, Candidates: []LocalArtworkCandidate{stale}},
		ArtworkSlotBackdrop: knownSlot(),
	}
	got := mergeObservedView(read, true, stored)
	want := LocalArtworkView{
		ArtworkSlotPoster:   knownSlot(fresh), // read cleanly: replaces the stored one
		ArtworkSlotLogo:     knownSlot(),      // not read cleanly: keeps the stored one
		ArtworkSlotBackdrop: knownSlot(),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scoped merge = %+v, want %+v", got, want)
	}
	if got := mergeObservedView(read, false, stored); !reflect.DeepEqual(got, stored) {
		t.Fatalf("unscoped merge = %+v, want the stored view %+v", got, stored)
	}
}

// A clear-art image a provider labels a logo is not one the write applies, so
// it does not stand in for the logo slot: with no library offering a logo, the
// selector clears a stale local logo instead of keeping it for a fallback that
// never lands.
func TestClearArtLabelledLogoIsNoFallback(t *testing.T) {
	clearArt := []RemoteImage{{ProviderID: "tvdb", Type: ImageLogo, URL: "https://artworks.example/clearart/1.png"}}
	if hasRemoteImageOfType(clearArt, ImageLogo) {
		t.Fatal("a clear-art image labeled a logo counts as a provider logo")
	}
	wordmark := []RemoteImage{{ProviderID: "tvdb", Type: ImageLogo, URL: "https://artworks.example/clearlogo/1.png"}}
	if !hasRemoteImageOfType(wordmark, ImageLogo) {
		t.Fatal("a provider wordmark logo does not count")
	}
}
