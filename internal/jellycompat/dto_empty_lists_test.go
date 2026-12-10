package jellycompat

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestItemListFieldsSendEmptyArraysWhenFilled covers the rest of #1097.
// Jellyfin leaves out null fields but sends empty arrays, and Roku clients
// index some of these arrays without checking for them. A list field the
// response fills is [] when the item has none; one it doesn't fill is absent.
func TestItemListFieldsSendEmptyArraysWhenFilled(t *testing.T) {
	m := newMapper(NewResourceIDCodec(), &config.Config{})
	item := upstreamListItem{ContentID: "movie-1", Type: "movie", Title: "No Lists"}

	requested := marshalItemJSON(t, m.itemFromList(item, false, nil, map[string]bool{"genres": true, "tags": true, "studios": true, "taglines": true}))
	for _, want := range []string{`"Genres":[]`, `"GenreItems":[]`, `"Tags":[]`, `"Studios":[]`, `"Taglines":[]`} {
		if !strings.Contains(requested, want) {
			t.Errorf("requested list field missing %s: %s", want, requested)
		}
	}

	unrequested := marshalItemJSON(t, m.itemFromList(item, false, nil, nil))
	for _, key := range []string{`"Genres"`, `"GenreItems"`, `"Tags"`, `"Studios"`, `"People"`, `"MediaSources"`} {
		if strings.Contains(unrequested, key) {
			t.Errorf("unrequested field %s present: %s", key, unrequested)
		}
	}

	detail := upstreamItemDetail{ContentID: "movie-1", Type: "movie", Title: "No Lists"}
	withPeople := marshalItemJSON(t, m.itemFromDetailWithFields(detail, false, nil, map[string]bool{"people": true}))
	if !strings.Contains(withPeople, `"People":[]`) {
		t.Errorf("requested People missing or not []: %s", withPeople)
	}

	// List endpoints that need detail data map every field, then keep only
	// the empty lists the request asked for.
	sourcesOnly := marshalItemJSON(t, m.itemFromDetailWithFields(detail, false, nil, map[string]bool{"mediasources": true}))
	if !strings.Contains(sourcesOnly, `"MediaSources":[]`) {
		t.Errorf("requested MediaSources on a movie without versions missing or not []: %s", sourcesOnly)
	}
	series := upstreamItemDetail{ContentID: "series-1", Type: "series", Title: "No Lists"}
	if got := marshalItemJSON(t, m.itemFromDetailWithFields(series, false, nil, map[string]bool{"mediasources": true})); strings.Contains(got, `"MediaSources"`) {
		t.Errorf("series has MediaSources: %s", got)
	}
	for _, key := range []string{`"MediaStreams"`, `"Chapters"`, `"Genres"`, `"GenreItems"`, `"Studios"`, `"Tags"`, `"Taglines"`,
		`"ProductionLocations"`, `"ExternalUrls"`, `"RemoteTrailers"`, `"LockedFields"`, `"People"`} {
		if strings.Contains(sourcesOnly, key) {
			t.Errorf("unrequested empty field %s present on the detail path: %s", key, sourcesOnly)
		}
	}

	// A full detail response still carries every list field.
	full := marshalItemJSON(t, m.itemFromDetail(detail, false, nil))
	for _, want := range []string{`"MediaSources":[]`, `"MediaStreams":[]`, `"Chapters":[]`, `"Tags":[]`, `"LockedFields":[]`, `"People":[]`} {
		if !strings.Contains(full, want) {
			t.Errorf("full detail missing %s: %s", want, full)
		}
	}
}

// TestDetailListFieldsHonorFields: a list endpoint that maps item details,
// such as an Ids list, sends the optional detail fields only when Fields asks
// for them, as Jellyfin does. Item detail still sends every field.
func TestDetailListFieldsHonorFields(t *testing.T) {
	m := newMapper(NewResourceIDCodec(), &config.Config{})
	detail := richTestDetail("movie-1", "movie", "Sample Film")
	optional := []string{"Overview", "Genres", "Studios", "Taglines", "ProductionLocations", "ProviderIds", "RemoteTrailers",
		"OriginalTitle", "SortName", "Path", "DateCreated", "People", "Chapters", "MediaStreams", "EnableMediaSourceDisplay"}

	sourcesOnly := decodeItemMap(t, m.itemFromDetailWithFields(detail, false, nil, map[string]bool{"mediasources": true}))
	if _, ok := sourcesOnly["MediaSources"]; !ok {
		t.Errorf("requested MediaSources missing: %v", sourcesOnly)
	}
	for _, key := range optional {
		if _, ok := sourcesOnly[key]; ok {
			t.Errorf("unrequested %s present on Fields=MediaSources", key)
		}
	}

	requested := decodeItemMap(t, m.itemFromDetailWithFields(detail, false, nil, parseRequestedFields(strings.Join(optional, ","))))
	full := decodeItemMap(t, m.itemFromDetail(detail, false, nil))
	for _, key := range optional {
		if _, ok := requested[key]; !ok {
			t.Errorf("requested %s missing", key)
		}
		if _, ok := full[key]; !ok {
			t.Errorf("item detail missing %s", key)
		}
	}
}

// richTestDetail is a movie or episode detail with every optional field and
// one version with a video, audio and subtitle stream and a chapter.
func richTestDetail(contentID, itemType, title string) upstreamItemDetail {
	airDate := "2025-05-01"
	added := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return upstreamItemDetail{
		ContentID: contentID, Type: itemType, Title: title, OriginalTitle: title + " Original", SortTitle: strings.ToLower(title),
		Year: 2025, Runtime: 95, AirDate: &airDate, Overview: "An overview.", Tagline: "A tagline.",
		Genres: []string{"Drama"}, Studios: []string{"A Studio"}, Countries: []string{"United States of America"},
		ImdbID: "tt1234567", TmdbID: "12345", UpdatedAt: added,
		Cast:   []catalog.CastCredit{{PersonID: "42", Name: "Lead Actor", Character: "Hero"}},
		Videos: []catalog.ItemVideoInfo{{Kind: "trailer", Site: "YouTube", SiteKey: "abc123", Name: "Trailer"}},
		Versions: []catalog.FileVersion{{
			FileID: 77, FilePath: "/media/" + contentID + ".mkv", Container: "mkv", Duration: 5700, AddedAt: added,
			VideoTracks:    []models.VideoTrack{{Codec: "hevc", Width: 3840, Height: 2160}},
			AudioTracks:    []models.AudioTrack{{Codec: "eac3", Language: "eng", Channels: 6, Default: true}},
			SubtitleTracks: []catalog.VersionSubtitleTrack{{Index: 0, Codec: "subrip", Language: "eng"}},
			Chapters:       []catalog.VersionChapter{{Index: 0, Title: "Opening", EndSeconds: 300}},
		}},
	}
}

func decodeItemMap(t *testing.T, item baseItemDTO) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(marshalItemJSON(t, item)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func marshalItemJSON(t *testing.T, item baseItemDTO) string {
	t.Helper()
	body, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
