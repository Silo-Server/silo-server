package metadata

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Remote credits enrich the NFO's by distinct person: a writer's two jobs are
// one person and a translated role does not matter, while two namesakes leave a
// name-only NFO credit without either one's IDs.
func TestFold_EnrichesNFOCreditsByDistinctPerson(t *testing.T) {
	t.Parallel()

	remoteCredit := func(name, tmdbID, photo string, kind models.PersonKind, character string) models.ItemPerson {
		return models.ItemPerson{Person: models.Person{Name: name, TmdbID: tmdbID, PhotoPath: photo}, Kind: kind, Character: character}
	}
	local := &MetadataResult{HasMetadata: true, People: []models.ItemPerson{
		crewMember("Jane Doe", models.PersonKindWriter),
		actor("Anna Schmidt", "Erzählerin"),
		actor("Chris Evans", ""),
	}}
	remote := &MetadataResult{HasMetadata: true, People: []models.ItemPerson{
		remoteCredit("Jane Doe", "55", "", models.PersonKindWriter, ""),
		remoteCredit("Jane Doe", "55", "", models.PersonKindWriter, ""),
		remoteCredit("Anna Schmidt", "7", "anna", models.PersonKindActor, "Narrator"),
		remoteCredit("Chris Evans", "16828", "first", models.PersonKindActor, ""),
		remoteCredit("Chris Evans", "123456", "second", models.PersonKindActor, ""),
	}}
	accumulator := &MetadataResult{}
	foldProviderResult(accumulator, local, "en", "nfo", true, nil)
	foldProviderResult(accumulator, remote, "en", "tmdb", false, nil)

	if len(accumulator.People) != 3 {
		t.Fatalf("people = %+v, want the three NFO credits", accumulator.People)
	}
	if writer := accumulator.People[0]; writer.TmdbID != "55" {
		t.Errorf("writer with two jobs = %+v, want TMDB ID 55", writer)
	}
	if narrator := accumulator.People[1]; narrator.TmdbID != "7" || narrator.PhotoPath != "anna" || narrator.Character != "Erzählerin" {
		t.Errorf("translated role = %+v, want the remote ID and photo and the NFO's role", narrator)
	}
	if namesake := accumulator.People[2]; namesake.TmdbID != "" || namesake.PhotoPath != "" {
		t.Errorf("name-only credit of two namesakes = %+v, want no ID or photo", namesake)
	}
}

// FieldReleaseDates locks Year and the release/air dates against refreshes.
func TestMerge_ReleaseDatesLockBlocksReplace(t *testing.T) {
	t.Parallel()

	source := &MetadataResult{
		HasMetadata:         true,
		Year:                1982,
		ReleaseDate:         "1982-06-25",
		DigitalReleaseDate:  "1999-10-26",
		PhysicalReleaseDate: "1992-03-11",
		FirstAirDate:        "1982-06-25",
		LastAirDate:         "1983-01-01",
	}
	target := &MetadataResult{
		Year:                1990,
		ReleaseDate:         "1990-01-01",
		DigitalReleaseDate:  "2001-01-01",
		PhysicalReleaseDate: "1995-01-01",
		FirstAirDate:        "1990-01-01",
		LastAirDate:         "1991-01-01",
	}

	// A scheduled refresh fills only empty fields, but a stored item still
	// takes the providers' current home release dates unless they are locked.
	filled := *target
	MergeMetadata(source, &filled, nil, MergeFillEmpty)
	refreshHomeReleaseDates(&filled, source, nil)
	if filled.ReleaseDate != "1990-01-01" || filled.DigitalReleaseDate != "1999-10-26" || filled.PhysicalReleaseDate != "1992-03-11" {
		t.Errorf("fill-empty refresh: %+v", filled)
	}
	locked := *target
	refreshHomeReleaseDates(&locked, source, []MetadataField{FieldReleaseDates})
	if locked.DigitalReleaseDate != "2001-01-01" || locked.PhysicalReleaseDate != "1995-01-01" {
		t.Errorf("locked refresh replaced home release dates: %+v", locked)
	}
	// A refresh keeps a date the provider stopped sending.
	undated := &MetadataResult{HasMetadata: true}
	refreshed := *target
	refreshHomeReleaseDates(&refreshed, undated, nil)
	if refreshed.DigitalReleaseDate != "2001-01-01" || refreshed.PhysicalReleaseDate != "1995-01-01" {
		t.Errorf("refresh dropped stored home release dates: %+v", refreshed)
	}

	MergeMetadata(source, target, []MetadataField{FieldReleaseDates}, MergeReplaceUnlocked)

	if target.Year != 1990 || target.ReleaseDate != "1990-01-01" || target.DigitalReleaseDate != "2001-01-01" || target.PhysicalReleaseDate != "1995-01-01" ||
		target.FirstAirDate != "1990-01-01" || target.LastAirDate != "1991-01-01" {
		t.Errorf("locked dates overwritten: %+v", target)
	}

	// Unlocked, replace mode applies the source values.
	MergeMetadata(source, target, nil, MergeReplaceUnlocked)
	if target.Year != 1982 || target.ReleaseDate != "1982-06-25" || target.DigitalReleaseDate != "1999-10-26" || target.PhysicalReleaseDate != "1992-03-11" {
		t.Errorf("unlocked replace did not apply: %+v", target)
	}
}
