package overlays

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func TestNormalizeCustomOverlayInput(t *testing.T) {
	validRef := strings.Repeat("a", 64) + ".webp"
	colID := "col-1"

	got, err := NormalizeCustomOverlayInput(CustomOverlayInput{
		Slug:   "kometa-genre",
		Name:   "Genre",
		Source: SourceItems,
		ValueImages: map[string]string{
			" Sci-Fi ": validRef,
		},
	})
	if err != nil || got.LabelMode != LabelModeStatic || got.ValueImages["Sci-Fi"] != validRef || got.DefaultPosition != "top-left" {
		t.Fatalf("valid items overlay = %+v err=%v", got, err)
	}

	invalid := []struct {
		name string
		in   CustomOverlayInput
	}{
		{"reserved slug", CustomOverlayInput{Slug: "capabilities", Name: "X", Label: "X", Source: SourceItems}},
		{"bad slug chars", CustomOverlayInput{Slug: "has_underscore", Name: "X", Label: "X", Source: SourceItems}},
		{"overlong slug", CustomOverlayInput{Slug: strings.Repeat("a", MaxSlugLength+1), Name: "X", Label: "X", Source: SourceItems}},
		{"bidi override in name", CustomOverlayInput{Slug: "ok", Name: "Bad\u202eName", Label: "X", Source: SourceItems}},
		{"control char in label", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "L1\nL2", Source: SourceItems}},
		{"bad accent", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, DefaultAccent: new("red")}},
		{"path traversal image", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, Image: new("../evil.webp")}},
		{"invalid position", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, DefaultPosition: "top-right"}},
		{"sort out of bounds", CustomOverlayInput{Slug: "ok", Name: "Ok", Label: "X", Source: SourceItems, SortOrder: MaxSortOrder + 1}},
		{"unknown source", CustomOverlayInput{Slug: "a", Name: "A", Label: "X", Source: "rule"}},
		{"unknown label mode", CustomOverlayInput{Slug: "a", Name: "A", Label: "X", Source: SourceItems, LabelMode: "field"}},
		{"collection requires id", CustomOverlayInput{Slug: "a", Name: "A", Label: "Pick", Source: SourceCollection}},
		{"items forbids collection", CustomOverlayInput{Slug: "a", Name: "A", Label: "Pick", Source: SourceItems, CollectionID: &colID}},
		{"duplicate normalized value_images key", CustomOverlayInput{Slug: "a", Name: "A", Label: "X", Source: SourceItems, ValueImages: map[string]string{"HDR": validRef, " HDR ": validRef}}},
		{"static collection rejects unrenderable value_images key", CustomOverlayInput{Slug: "a", Name: "A", Source: SourceCollection, CollectionID: &colID, ValueImages: map[string]string{"HDR": validRef}}},
	}
	for _, tc := range invalid {
		if _, err := NormalizeCustomOverlayInput(tc.in); !errors.Is(err, ErrCustomOverlayValidation) {
			t.Errorf("%s: got err=%v, want ErrCustomOverlayValidation", tc.name, err)
		}
	}
}

func TestCollectionAccessGuards(t *testing.T) {
	lib1Only := AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{1}}
	lib2Hidden := AccessScope{NarrowsCatalog: true, DisabledLibraryIDs: []int{2}}

	// A collection badge follows browse visibility: at least one placement
	// library must be one the viewer may open and has not hidden.
	if !collectionAllowedForAccess([]int{1, 2}, lib1Only) || collectionAllowedForAccess([]int{2}, lib1Only) ||
		collectionAllowedForAccess([]int{2}, lib2Hidden) || collectionAllowedForAccess(nil, lib2Hidden) {
		t.Fatal("collection placement access check mismatch")
	}
}

func TestBadgePlanAndWritePreconditions(t *testing.T) {
	lib1Only := AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{1}}
	defs := []cachedDef{
		{id: 1, slug: "explicit", source: SourceItems},
		{id: 2, slug: "picks", source: SourceCollection, collectionID: "col-a", collectionIsStored: true, collectionLibIDs: []int{1}},
		{id: 3, slug: "elsewhere", source: SourceCollection, collectionID: "col-b", collectionIsStored: true, collectionLibIDs: []int{2}},
		{id: 4, slug: "smart", source: SourceCollection, collectionID: "col-c", collectionIsStored: false, collectionLibIDs: []int{1}},
	}
	// Explicit items reach every viewer; a collection only when it is stored
	// and placed in a library the viewer may open.
	plan := planBadgeLookup(defs, lib1Only)
	if len(plan.itemOverlayIDs) != 1 || plan.itemOverlayIDs[0] != 1 || len(plan.collectionIDs) != 1 || plan.collectionIDs[0] != "col-a" {
		t.Fatalf("plan = items:%v collections:%v, want [1] [col-a]", plan.itemOverlayIDs, plan.collectionIDs)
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
