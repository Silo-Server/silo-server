package overlays

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

type stubRuleCompiler struct {
	meta RuleMeta
	err  error
}

func (s stubRuleCompiler) NormalizeRule(raw json.RawMessage) (json.RawMessage, RuleMeta, error) {
	if s.err != nil {
		return nil, RuleMeta{}, s.err
	}
	return raw, s.meta, nil
}

func (s stubRuleCompiler) MatchSQL(json.RawMessage, bool, int, []int) (string, []any, error) {
	return "", nil, errors.New("unused")
}

func (s stubRuleCompiler) ResolveExternalRefs(context.Context, ExternalRefBatch) (ExternalRefMatches, error) {
	return ExternalRefMatches{}, nil
}

func TestNormalizeCustomOverlayInput(t *testing.T) {
	validRef := strings.Repeat("a", 64) + ".webp"
	colID := "col-1"
	lim10, limOver := 10, MaxRankedRuleMatches+1

	got, _, err := NormalizeCustomOverlayInput(CustomOverlayInput{
		Slug:       "primary-genre",
		Name:       "Primary Genre",
		Source:     SourceAll,
		MediaScope: mediaTypeMovie,
		LabelMode:  LabelModeField,
		ValueField: "genre",
		ValueImages: map[string]string{
			"Sci-Fi": validRef,
		},
	}, nil)
	if err != nil || got.ValueField != "genre" || got.ValueImages["Sci-Fi"] != validRef || got.DefaultPosition != "top-left" {
		t.Fatalf("valid all+field = %+v err=%v", got, err)
	}

	if _, _, err := NormalizeCustomOverlayInput(CustomOverlayInput{
		Slug: "top-10", Name: "Top 10", Source: SourceRule, LabelMode: LabelModeRank,
		QueryDefinition: json.RawMessage(`{"limit":10}`),
	}, stubRuleCompiler{meta: RuleMeta{Limit: &lim10}}); err != nil {
		t.Fatalf("ranked top-10 failed: %v", err)
	}

	invalid := []struct {
		name string
		in   CustomOverlayInput
		comp RuleCompiler
	}{
		{"reserved slug", CustomOverlayInput{Slug: "capabilities", Name: "X", Label: "X", Source: SourceItems}, nil},
		{"bad slug chars", CustomOverlayInput{Slug: "has_underscore", Name: "X", Label: "X", Source: SourceItems}, nil},
		{"overlong slug", CustomOverlayInput{Slug: strings.Repeat("a", MaxSlugLength+1), Name: "X", Label: "X", Source: SourceItems}, nil},
		{"bidi override in name", CustomOverlayInput{Slug: "ok", Name: "Bad\u202eName", Label: "X", Source: SourceItems}, nil},
		{"control char in label", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "L1\nL2", Source: SourceItems}, nil},
		{"bad accent", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, DefaultAccent: new("red")}, nil},
		{"path traversal image", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, Image: new("../evil.webp")}, nil},
		{"invalid position", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, DefaultPosition: "top-right"}, nil},
		{"sort out of bounds", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, SortOrder: MaxSortOrder + 1}, nil},
		{"all + rank rejected", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceAll, LabelMode: LabelModeRank}, nil},
		{"field allowlist", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceAll, LabelMode: LabelModeField, ValueField: "password_hash"}, nil},
		{"collection requires id", CustomOverlayInput{Slug: "a", Name: "A", Label: "Pick", Source: SourceCollection}, nil},
		{"collection forbids query", CustomOverlayInput{Slug: "a", Name: "A", Label: "Pick", Source: SourceCollection, CollectionID: &colID, QueryDefinition: json.RawMessage(`{}`)}, nil},
		{"items forbids collection", CustomOverlayInput{Slug: "a", Name: "A", Label: "Pick", Source: SourceItems, CollectionID: &colID}, nil},
		{"rule requires compiler", CustomOverlayInput{Slug: "a", Name: "A", Label: "X", Source: SourceRule, QueryDefinition: json.RawMessage(`{}`)}, nil},
		{"ranked rule requires limit", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceRule, LabelMode: LabelModeRank, QueryDefinition: json.RawMessage(`{}`)}, stubRuleCompiler{meta: RuleMeta{}}},
		{"ranked rule enforces cap", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceRule, LabelMode: LabelModeRank, QueryDefinition: json.RawMessage(`{}`)}, stubRuleCompiler{meta: RuleMeta{Limit: &limOver}}},
		{"duplicate normalized value_images key", CustomOverlayInput{Slug: "a", Name: "A", Label: "X", Source: SourceItems, ValueImages: map[string]string{"HDR": validRef, " HDR ": validRef}}, nil},
		{"static non-items rejects unrenderable value_images key", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceCollection, CollectionID: &colID, ValueImages: map[string]string{"HDR": validRef}}, nil},
	}
	for _, tc := range invalid {
		if _, _, err := NormalizeCustomOverlayInput(tc.in, tc.comp); !errors.Is(err, ErrCustomOverlayValidation) {
			t.Errorf("%s: got err=%v, want ErrCustomOverlayValidation", tc.name, err)
		}
	}
}

func TestRuleAndCollectionAccessGuards(t *testing.T) {
	lim := 10
	unrestricted := AccessScope{}
	kidProfile := AccessScope{NarrowsCatalog: true, MaturityActive: true}
	lib1Only := AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{1}}
	lib2Hidden := AccessScope{NarrowsCatalog: true, DisabledLibraryIDs: []int{2}}

	// Ranked or limited Top-N overlays are hidden from maturity-restricted profiles
	// and from viewers who cannot see every library in the rule's scope.
	if !ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim}, unrestricted) {
		t.Fatal("unrestricted viewer must see top-N rule")
	}
	if ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim}, kidProfile) {
		t.Fatal("maturity-restricted viewer must not see global top-N rank")
	}
	if ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim}, lib1Only) {
		t.Fatal("library-restricted viewer must not see all-libraries top-N rank")
	}
	if !ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim, LibraryIDs: []int{1}}, lib1Only) {
		t.Fatal("viewer with access to the rule's sole library should see its top-N rank")
	}
	// An unrestricted profile that hid a library from its own browsing can
	// still open it, so its Top-N and file badges stay.
	if !ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim, LibraryIDs: []int{1, 2}}, lib2Hidden) ||
		!ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim}, lib2Hidden) ||
		!ruleAllowedForAccess(LabelModeStatic, RuleMeta{HasFileFilter: true}, lib2Hidden) {
		t.Fatal("a library the profile hid itself must not suppress rule badges")
	}
	lib1HidingLib2 := AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{1}, HiddenLibraryIDs: []int{2}}
	if !ruleAllowedForAccess(LabelModeRank, RuleMeta{Limit: &lim, LibraryIDs: []int{1, 2}}, lib1HidingLib2) {
		t.Fatal("a restricted profile's own hidden library must not suppress rule badges")
	}
	if collectionAllowedForAccess([]int{2}, lib1HidingLib2) {
		t.Fatal("a collection only in a hidden library stays out of browsing, so its badges stay off")
	}

	// File-based static filter hides when viewer lacks access to all rule libraries.
	if ruleAllowedForAccess(LabelModeStatic, RuleMeta{HasFileFilter: true}, lib1Only) {
		t.Fatal("cross-library file rule must not leak file facts to library-restricted viewer")
	}
	if !ruleAllowedForAccess(LabelModeStatic, RuleMeta{HasFileFilter: true, LibraryIDs: []int{1}}, lib1Only) {
		t.Fatal("single-library file rule in allowed library should remain visible")
	}
	if !ruleAllowedForAccess(LabelModeStatic, RuleMeta{}, kidProfile) {
		t.Fatal("non-limited metadata static rule should remain visible on accessible cards")
	}
	// A plain rule scoped to a library the viewer may not open would reveal
	// that a title it can see also sits there.
	if ruleAllowedForAccess(LabelModeStatic, RuleMeta{LibraryIDs: []int{2}}, lib1Only) {
		t.Fatal("static rule scoped to a withheld library must not badge a restricted viewer's cards")
	}
	if !ruleAllowedForAccess(LabelModeStatic, RuleMeta{LibraryIDs: []int{1}}, lib1Only) {
		t.Fatal("static rule scoped to an allowed library should remain visible")
	}

	// Collection placement checks.
	if !collectionAllowedForAccess([]int{1, 2}, lib1Only) || collectionAllowedForAccess([]int{2}, lib1Only) ||
		collectionAllowedForAccess([]int{2}, lib2Hidden) || collectionAllowedForAccess(nil, lib2Hidden) {
		t.Fatal("collection placement access check mismatch")
	}

}

func TestBadgePlanAndWritePreconditions(t *testing.T) {
	unrestricted := AccessScope{}
	kidProfile := AccessScope{NarrowsCatalog: true, MaturityActive: true}

	// planBadgeLookup: unpublished/reset rules are skipped; invalid rule metadata
	// fails closed for narrowed viewers; narrowed viewers pin items (0) and rules
	// (publishedGen) while unrestricted viewers pass expected_gen=-1.
	defs := []cachedDef{
		{id: 1, slug: "unpub", source: SourceRule, publishedGen: 3, hasPublishedRule: false, ruleMetaValid: true},
		{id: 2, slug: "invalid", source: SourceRule, publishedGen: 4, hasPublishedRule: true, ruleMetaValid: false},
		{id: 3, slug: "safe", source: SourceRule, publishedGen: 7, hasPublishedRule: true, publishedLabelMode: LabelModeStatic, ruleMetaValid: true},
		{id: 4, slug: "explicit", source: SourceItems},
	}
	kidPlan := planBadgeLookup(defs, kidProfile)
	if len(kidPlan.storedIDs) != 2 || kidPlan.storedIDs[0] != 3 || kidPlan.storedGens[0] != 7 || kidPlan.storedIDs[1] != 4 || kidPlan.storedGens[1] != 0 {
		t.Fatalf("kid plan = ids:%v gens:%v, want [3 4] [7 0]", kidPlan.storedIDs, kidPlan.storedGens)
	}
	fullPlan := planBadgeLookup(defs, unrestricted)
	if len(fullPlan.storedIDs) != 3 || fullPlan.storedGens[0] != -1 || fullPlan.storedGens[1] != -1 || fullPlan.storedGens[2] != -1 {
		t.Fatalf("unrestricted plan = ids:%v gens:%v, want 3 ids with [-1 -1 -1]", fullPlan.storedIDs, fullPlan.storedGens)
	}

	// Guarded writes losing a concurrent deletion return ErrCustomOverlayRevisionMismatch (412),
	// and RejectIf blocks only excluded tags while allowing other revisions.
	if err := checkPrecondition(WritePrecondition{Mode: PreconditionMatch, ExpectedID: 7, ExpectedRevision: 1}, false, CustomOverlay{}); !errors.Is(err, ErrCustomOverlayRevisionMismatch) {
		t.Fatalf("missing row on PreconditionMatch: got %v, want ErrCustomOverlayRevisionMismatch", err)
	}
	if err := checkPrecondition(WritePrecondition{Mode: PreconditionMustExist}, false, CustomOverlay{}); !errors.Is(err, ErrCustomOverlayRevisionMismatch) {
		t.Fatalf("missing row on PreconditionMustExist: got %v, want ErrCustomOverlayRevisionMismatch", err)
	}
	excludeRev1 := WritePrecondition{Mode: PreconditionMustExist, RejectIf: func(cur CustomOverlay) bool { return cur.Revision == 1 }}
	if err := checkPrecondition(excludeRev1, true, CustomOverlay{ID: 7, Revision: 2}); err != nil {
		t.Fatalf("RejectIf on non-excluded revision: got %v, want nil", err)
	}
	if err := checkPrecondition(excludeRev1, true, CustomOverlay{ID: 7, Revision: 1}); !errors.Is(err, ErrCustomOverlayRevisionMismatch) {
		t.Fatalf("RejectIf on excluded revision: got %v, want ErrCustomOverlayRevisionMismatch", err)
	}
}

func TestExternalIDValidationAndCheckUploadType(t *testing.T) {
	if got := normalizeTMDBID("1931-disney-gummi-bears"); got != "1931" {
		t.Fatalf("normalizeTMDBID slugged = %q, want 1931", got)
	}
	if got := normalizeTMDBID("238"); got != "238" {
		t.Fatalf("normalizeTMDBID numeric = %q, want 238", got)
	}
	for _, bad := range []ItemRef{
		{},
		{ContentID: "a", ImdbID: "tt1"},
		{TmdbID: "238"},
		{ImdbID: "tt1", MediaType: "movie"},
	} {
		if err := validateItemRef(bad, "body.items[0]"); !errors.Is(err, ErrCustomOverlayValidation) {
			t.Errorf("validateItemRef(%+v) = %v, want validation error", bad, err)
		}
	}

	img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.NRGBA{R: 255, G: 200, B: 0, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	for _, ct := range []string{"image/png", "application/octet-stream", ""} {
		if err := checkUploadType(ct, pngBytes); err != nil {
			t.Errorf("checkUploadType(%q, png) = %v; want nil", ct, err)
		}
	}
	if err := checkUploadType("application/octet-stream", []byte("<svg><script>alert(1)</script></svg>")); !errors.Is(err, ErrUnsupportedImage) {
		t.Fatalf("SVG bytes: got %v, want ErrUnsupportedImage", err)
	}
	if err := checkUploadType("image/png", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")); !errors.Is(err, ErrUnsupportedImage) {
		t.Fatalf("GIF claiming PNG: got %v, want ErrUnsupportedImage", err)
	}
	if err := checkUploadType("image/png", nil); !errors.Is(err, ErrUnsupportedImage) {
		t.Fatalf("empty bytes: got %v, want ErrUnsupportedImage", err)
	}
	if err := checkUploadType("image/png", make([]byte, MaxImageUploadBytes+1)); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized bytes: got %v, want ErrImageTooLarge", err)
	}
	if _, err := NewImageLibrary(nil, nil).Upload(context.Background(), "Logo", "image/png", pngBytes); !errors.Is(err, ErrImageStorageUnavailable) {
		t.Fatalf("nil storage upload: got %v, want ErrImageStorageUnavailable", err)
	}
}
