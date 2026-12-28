package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// mutate changes one thing about a valid restore set.
type mutate = func(index *RestoreSetIndex, entries *[]testEntry)

// testEntry is one tar entry a hostile-archive case can rewrite freely.
type testEntry struct {
	name     string
	data     []byte
	typeflag byte
	linkname string
	size     int64 // overrides len(data) when non-zero
	// beforeIndex places the entry ahead of restore-set.json.
	beforeIndex bool
}

// testRestoreSet is a valid restore set: every section, a plugin with its
// archive, and blobs for each section that carries them, including an
// artwork variant beside its original.
func testRestoreSet() (RestoreSetIndex, []testEntry) {
	settings := mustJSON(SettingsDocument{Settings: []SettingEntry{{Key: "branding.server_name", Value: "Home"}}})
	libraries := mustJSON(LibrariesDocument{Libraries: []LibraryEntry{{ID: 3, Name: "Movies", Type: "movies", Paths: []string{"/media/movies"}, TrailerKinds: []string{}, Poster: "library-posters/3.jpg"}}})
	archive := []byte("PK-not-really-a-zip")
	archiveSum := sha256.Sum256(archive)
	archiveDigest := FileDigest{Path: "plugins/tmdb/archive.bin", Size: int64(len(archive)), SHA256: hex.EncodeToString(archiveSum[:])}
	plugin := mustJSON(PluginDocument{PluginID: "tmdb", Version: "1.0.0", Enabled: true, InstallationID: 7, Archive: archiveDigest,
		Configs: []PluginConfigEntry{{Key: "global", Value: json.RawMessage(`{"a":1}`)}}})
	original := "collection-images/c1/poster/original.abcd.jpg"
	collections := mustJSON(CollectionsDocument{
		Collections: []CollectionEntry{{ID: "c1", LibraryID: 3, Libraries: []CollectionLib{{LibraryID: 3}}, Title: "Favorites", Poster: original, Items: []string{"m1"}}},
		TemplateCollections: []TemplateCollectionEntry{{ID: "t1", BundleID: "core_defaults", TemplateID: "tmdb_popular_movies",
			ManagementKey: TemplateManagementKey("core_defaults", "tmdb_popular_movies", 3), LibraryID: 3, Libraries: []CollectionLib{{LibraryID: 3}}, Title: "Popular"}},
		ItemArtwork: []ItemArtworkEntry{}, Branding: []BrandingEntry{},
	})
	library := 3
	homeSections := mustJSON(HomeSectionsDocument{Sections: []HomeSectionEntry{
		// An untitled section, as bulk section creation stores one.
		{ID: "s1", Scope: "home", SectionType: "collection", Title: "", Featured: true, ItemLimit: 20, Config: json.RawMessage(`{"library_collection_id":"c1"}`), Enabled: true, WebOnly: true},
		{ID: "s2", Scope: "library", LibraryID: &library, SectionType: "collection", Title: "Picks", ItemLimit: 20, Config: json.RawMessage(`{"library_collection_id":"m1"}`), Enabled: true,
			Collection: &SectionCollectionEntry{CollectionEntry: CollectionEntry{ID: "m1", LibraryID: 3, Libraries: []CollectionLib{{LibraryID: 3}}, Title: "Picks", Items: []string{"m1"}}, ManagementKey: "s2"}},
	}})
	avatar := "profile-avatars/5/p1/original.webp"
	users := mustJSON(testUserDocument(5, "upload:"+avatar))
	digest := func(path string, data []byte) FileDigest {
		sum := sha256.Sum256(data)
		return FileDigest{Path: path, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	}
	index := RestoreSetIndex{Format: restoreSetFormat, Version: restoreSetVersion, ServerID: "server-a", CreatedAt: time.Unix(0, 0).UTC(),
		Sections: []SectionIndex{
			{ID: SectionLibraries, Count: 1, Files: []FileDigest{digest("libraries.json", libraries)}, Blobs: []string{"library-posters/3.jpg"}},
			{ID: SectionPlugins, Count: 1, Files: []FileDigest{digest("plugins/tmdb/plugin.json", plugin), archiveDigest}, Blobs: []string{}},
			{ID: SectionSettings, Count: 1, Files: []FileDigest{digest("settings.json", settings)}, Blobs: []string{}},
			{ID: SectionUsers, Count: 1, Files: []FileDigest{digest("users/5.json", users)}, Blobs: []string{avatar}},
			{ID: SectionCollections, Count: 2, Files: []FileDigest{digest("collections.json", collections)}, Blobs: []string{original}},
			{ID: SectionHomeSections, Count: 2, Files: []FileDigest{digest(homeSectionsDocumentName, homeSections)}, Blobs: []string{}},
		}}
	entries := []testEntry{
		{name: "libraries.json", data: libraries},
		{name: "plugins/tmdb/plugin.json", data: plugin},
		{name: "plugins/tmdb/archive.bin", data: archive},
		{name: "settings.json", data: settings},
		{name: "users/5.json", data: users},
		{name: "collections.json", data: collections},
		{name: homeSectionsDocumentName, data: homeSections},
		{name: "blobs/" + avatar, data: []byte("avatar")},
		{name: "blobs/profile-avatars/5/p1/w256.webp", data: []byte("avatar small")},
		{name: "blobs/library-posters/3.jpg", data: []byte("poster")},
		{name: "blobs/" + original, data: []byte("original")},
		{name: "blobs/collection-images/c1/poster/w300.abcd.jpg", data: []byte("variant")},
	}
	return index, entries
}

// testUserDocument is one account with one profile that has an avatar and
// a rating.
func testUserDocument(id int, avatar string) UserDocument {
	return UserDocument{
		Account: AccountEntry{ID: id, Username: "alice", Email: "alice@example.test", Role: "user", Permissions: []string{}, LiveTVTargets: []string{}},
		Profiles: []ProfileEntry{{ID: "p1", Name: "Main", Avatar: avatar, IsPrimary: true, AllowedLibraryIDs: []int{},
			Data: map[string]json.RawMessage{"ratings": json.RawMessage(`{"ratings":[{"item":"m1","rating":4,"rated_at":"2026-01-01T00:00:00Z"}]}`)}}},
		Items: []ItemRef{{ContentID: "m1", Kind: "movie", Title: "One"}},
	}
}

// userCase rewrites users/5.json.
func userCase(fn func(*UserDocument)) func(*RestoreSetIndex, *[]testEntry) {
	return func(_ *RestoreSetIndex, entries *[]testEntry) {
		for i := range *entries {
			if (*entries)[i].name == "users/5.json" {
				doc := testUserDocument(5, "upload:profile-avatars/5/p1/original.webp")
				fn(&doc)
				(*entries)[i].data = mustJSON(doc)
			}
		}
	}
}

func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func buildTar(t *testing.T, index RestoreSetIndex, entries []testEntry) []byte {
	t.Helper()
	var all []testEntry
	for _, e := range entries {
		if e.beforeIndex {
			all = append(all, e)
		}
	}
	all = append(all, testEntry{name: restoreSetIndexName, data: mustJSON(index)})
	for _, e := range entries {
		if !e.beforeIndex {
			all = append(all, e)
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range all {
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		size := int64(len(e.data))
		if e.size != 0 {
			size = e.size
		}
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: size, Typeflag: typeflag, Linkname: e.linkname, Format: tar.FormatPAX}
		if typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestReadRestoreSetChecksBeforeDecoding: an index that does not match the
// manifest's digest is refused before it is decoded, a failed archive check
// stops the read before any document is decoded, and documents larger than
// a restore set may hold are refused from the index alone.
func TestReadRestoreSetChecksBeforeDecoding(t *testing.T) {
	ctx := context.Background()
	index, entries := testRestoreSet()
	data := buildTar(t, index, entries)
	sum := sha256.Sum256(mustJSON(index))
	if _, err := ReadRestoreSet(ctx, bytes.NewReader(data), ReadOptions{IndexSHA256: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatalf("matching index digest: %v", err)
	}
	if _, err := ReadRestoreSet(ctx, bytes.NewReader(data), ReadOptions{IndexSHA256: strings.Repeat("0", 64)}); err == nil || !strings.Contains(err.Error(), "does not match the digest its manifest records") {
		t.Fatalf("another index digest = %v", err)
	}

	// A document that would fail to decode: the archive check runs first.
	bIndex, bEntries := testRestoreSet()
	for i := range bEntries {
		if bEntries[i].name == settingsDocumentName {
			bEntries[i].data = []byte("{not json")
		}
	}
	resyncDigests(&bIndex, bEntries)
	refused := errors.New("the archive is not the one its manifest records")
	if _, err := ReadRestoreSet(ctx, bytes.NewReader(buildTar(t, bIndex, bEntries)), ReadOptions{Verify: func() error { return refused }}); !errors.Is(err, refused) {
		t.Fatalf("read with a failing archive check = %v, want the check's error", err)
	}

	for name, change := range map[string]func(*RestoreSetIndex){
		"documents over the budget": func(index *RestoreSetIndex) {
			for i := range index.Sections {
				for j := range index.Sections[i].Files {
					if path.Base(index.Sections[i].Files[j].Path) != pluginArchiveName {
						index.Sections[i].Files[j].Size = maxRestoreSetDocument
					}
				}
			}
		},
		"an oversized plugin document": func(index *RestoreSetIndex) {
			for i := range index.Sections {
				for j := range index.Sections[i].Files {
					if path.Base(index.Sections[i].Files[j].Path) == pluginDocumentName {
						index.Sections[i].Files[j].Size = maxPluginDocument + 1
					}
				}
			}
		},
	} {
		index, entries := testRestoreSet()
		change(&index)
		if _, err := ReadRestoreSet(ctx, bytes.NewReader(buildTar(t, index, entries)), ReadOptions{}); err == nil || !strings.Contains(err.Error(), restoreSetIndexName) {
			t.Fatalf("%s: %v, want the index refused", name, err)
		}
	}
}

// TestReadRestoreSetRefusesHostileArchives: restore sets are untrusted input,
// uploaded or read from a destination something else can write. Each case
// changes one thing about a valid archive.
func TestReadRestoreSetRefusesHostileArchives(t *testing.T) {
	replace := func(name string, fn func(*testEntry)) mutate {
		return func(_ *RestoreSetIndex, entries *[]testEntry) {
			for i := range *entries {
				if (*entries)[i].name == name {
					fn(&(*entries)[i])
				}
			}
		}
	}
	add := func(e testEntry) mutate {
		return func(_ *RestoreSetIndex, entries *[]testEntry) { *entries = append(*entries, e) }
	}
	section := func(id string, fn func(*SectionIndex)) mutate {
		return func(index *RestoreSetIndex, _ *[]testEntry) {
			for i := range index.Sections {
				if index.Sections[i].ID == id {
					fn(&index.Sections[i])
				}
			}
		}
	}
	cases := map[string]mutate{
		"symlink":        add(testEntry{name: "blobs/library-posters/x.jpg", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}),
		"absolute path":  add(testEntry{name: "/settings.json", data: []byte("{}")}),
		"parent segment": add(testEntry{name: "blobs/../settings.json", data: []byte("{}")}),
		"duplicate path": func(_ *RestoreSetIndex, e *[]testEntry) {
			for _, entry := range *e {
				if entry.name == "settings.json" {
					*e = append(*e, entry)
					return
				}
			}
		},
		"unlisted file":     add(testEntry{name: "users/a.json", data: []byte("{}")}),
		"unreferenced blob": add(testEntry{name: "blobs/library-posters/9.jpg", data: []byte("x")}),
		"index not first":   replace("settings.json", func(e *testEntry) { e.beforeIndex = true }),
		"document changed": replace("settings.json", func(e *testEntry) {
			e.data = bytes.Replace(e.data, []byte("Home"), []byte("Hack"), 1)
		}),
		"archive changed":              replace("plugins/tmdb/archive.bin", func(e *testEntry) { e.data = []byte("PK-not-really-a-zip!") }),
		"listed file missing":          func(_ *RestoreSetIndex, e *[]testEntry) { *e = (*e)[1:] },
		"unknown field":                replace("settings.json", func(e *testEntry) { e.data = []byte(`{"settings":[],"extra":1}`) }),
		"oversized document":           replace("settings.json", func(e *testEntry) { e.size = maxRestoreSetDocument + 1; e.data = make([]byte, maxRestoreSetDocument+1) }),
		"count disagrees":              section(SectionSettings, func(s *SectionIndex) { s.Count = 2 }),
		"unknown section":              section(SectionSettings, func(s *SectionIndex) { s.ID = "widgets" }),
		"file under the wrong section": section(SectionSettings, func(s *SectionIndex) { s.Files[0].Path = "libraries.json" }),
		"blob key outside prefixes":    section(SectionLibraries, func(s *SectionIndex) { s.Blobs = append(s.Blobs, "profile-avatars/a.jpg") }),
		"server id with a slash":       func(i *RestoreSetIndex, _ *[]testEntry) { i.ServerID = "../x" },
		"not a restore set":            func(i *RestoreSetIndex, _ *[]testEntry) { i.Format = "something-else" },
		"document points at an unlisted blob": replace("libraries.json", func(e *testEntry) {
			e.data = mustJSON(LibrariesDocument{Libraries: []LibraryEntry{{ID: 3, Name: "a", Type: "movies", Paths: []string{"/a"}, Poster: "library-posters/other.jpg"}}})
		}),
		"plugin document names another plugin": replace("plugins/tmdb/plugin.json", func(e *testEntry) {
			var doc PluginDocument
			_ = json.Unmarshal(e.data, &doc)
			doc.PluginID = "other"
			e.data = mustJSON(doc)
		}),
	}
	refuseAll(t, cases)
}

// refuseAll applies each case to a valid restore set and requires the
// reader to refuse the result.
func refuseAll(t *testing.T, cases map[string]func(*RestoreSetIndex, *[]testEntry)) {
	t.Helper()
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			index, entries := testRestoreSet()
			fn(&index, &entries)
			// Keep document digests in step with edits made to test something
			// other than the digest check itself.
			if name != "document changed" && name != "archive changed" {
				resyncDigests(&index, entries)
			}
			data := buildTar(t, index, entries)
			if _, err := ReadRestoreSet(context.Background(), bytes.NewReader(data), ReadOptions{}); err == nil {
				t.Fatal("ReadRestoreSet accepted it")
			} else {
				t.Log(err)
			}
		})
	}
}

// TestReadRestoreSetRefusesHostileUserDocuments: the users section carries
// password and PIN hashes and access fields, so its documents get the same
// checks, and a version 1 set may not hold it at all.
func TestReadRestoreSetRefusesHostileUserDocuments(t *testing.T) {
	replace := func(name string, fn func(*testEntry)) func(*RestoreSetIndex, *[]testEntry) {
		return func(_ *RestoreSetIndex, entries *[]testEntry) {
			for i := range *entries {
				if (*entries)[i].name == name {
					fn(&(*entries)[i])
				}
			}
		}
	}
	refuseAll(t, map[string]func(*RestoreSetIndex, *[]testEntry){
		"users in a version 1 set":                     func(i *RestoreSetIndex, _ *[]testEntry) { i.Version = 1 },
		"Live TV targets in an older set":              func(i *RestoreSetIndex, _ *[]testEntry) { i.Version = 8 },
		"a current account missing its Live TV limits": userCase(func(d *UserDocument) { d.Account.LiveTVTargets = nil }),
		"an owner flag in a user document": replace("users/5.json", func(e *testEntry) {
			e.data = bytes.Replace(e.data, []byte(`"role":"user"`), []byte(`"role":"user","is_owner":true`), 1)
		}),
		"avatar not listed": userCase(func(d *UserDocument) { d.Profiles[0].Avatar = "upload:profile-avatars/5/p9/original.webp" }),
	})
	// A document whose own values no restore could write leaves that
	// account out, listed, and the rest of the set readable.
	for name, edit := range map[string]func(*RestoreSetIndex, *[]testEntry){
		"user document of another account": replace("users/5.json", func(e *testEntry) {
			e.data = mustJSON(testUserDocument(6, "upload:profile-avatars/5/p1/original.webp"))
		}),
		"a malformed Live TV target": userCase(func(d *UserDocument) { d.Account.LiveTVTargets = []string{"invalid"} }),
		"an unknown role":            userCase(func(d *UserDocument) { d.Account.Role = "owner" }),
		"unknown profile data":       userCase(func(d *UserDocument) { d.Profiles[0].Data["passwords"] = json.RawMessage(`{}`) }),
		"repeated profile id":        userCase(func(d *UserDocument) { d.Profiles = append(d.Profiles, d.Profiles[0]) }),
		"a Watch Party guest's profile id": userCase(func(d *UserDocument) {
			d.Profiles[0].ID = "guest:3f0c2a52-6f7c-4f0e-9d0e-0a4b1c2d3e4f"
		}),
		"avatar outside the avatars": userCase(func(d *UserDocument) { d.Profiles[0].Avatar = "upload:library-posters/3.jpg" }),
	} {
		t.Run(name, func(t *testing.T) {
			index, entries := testRestoreSet()
			edit(&index, &entries)
			resyncDigests(&index, entries)
			rs, err := ReadRestoreSet(context.Background(), bytes.NewReader(buildTar(t, index, entries)), ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(rs.Users) != 0 || len(rs.Unusable) != 1 || rs.Unusable[0].Section != SectionUsers {
				t.Fatalf("users %d, unusable %+v", len(rs.Users), rs.Unusable)
			}
		})
	}
}

// resyncDigests rewrites the index digests of documents a case replaced.
func resyncDigests(index *RestoreSetIndex, entries []testEntry) {
	byName := map[string][]byte{}
	for _, e := range entries {
		byName[e.name] = e.data
	}
	for i := range index.Sections {
		for j, f := range index.Sections[i].Files {
			if data, ok := byName[f.Path]; ok && !strings.HasSuffix(f.Path, pluginArchiveName) {
				sum := sha256.Sum256(data)
				index.Sections[i].Files[j].Size, index.Sections[i].Files[j].SHA256 = int64(len(data)), hex.EncodeToString(sum[:])
			}
		}
	}
}

// TestReadRestoreSetReadsEveryFormatVersion: this server reads sets of
// format 1 and 2 beside its own. An older set holds none of what a later version added, and
// one that claims an older version while holding it is refused, as an older
// server would refuse it.
func TestReadRestoreSetReadsEveryFormatVersion(t *testing.T) {
	dropSection := func(index *RestoreSetIndex, entries *[]testEntry, id string) {
		spec, _ := sectionByID(id)
		var sections []SectionIndex
		for _, si := range index.Sections {
			if si.ID != id {
				sections = append(sections, si)
			}
		}
		index.Sections = sections
		var kept []testEntry
		for _, e := range *entries {
			if _, owned := spec.ownsFile(e.name); !owned && !strings.HasPrefix(e.name, "blobs/profile-avatars/") {
				kept = append(kept, e)
			}
		}
		*entries = kept
	}
	dropTemplates := func(index *RestoreSetIndex, entries *[]testEntry) {
		for i := range *entries {
			if (*entries)[i].name == collectionsDocumentName {
				var doc CollectionsDocument
				_ = json.Unmarshal((*entries)[i].data, &doc)
				doc.TemplateCollections = nil
				(*entries)[i].data = mustJSON(doc)
			}
		}
		for i := range index.Sections {
			if index.Sections[i].ID == SectionCollections {
				index.Sections[i].Count = 1
			}
		}
		resyncDigests(index, *entries)
	}
	read := func(index RestoreSetIndex, entries []testEntry) error {
		_, err := ReadRestoreSet(context.Background(), bytes.NewReader(buildTar(t, index, entries)), ReadOptions{})
		return err
	}
	for _, c := range []struct {
		name    string
		version int
		edit    func(*RestoreSetIndex, *[]testEntry)
		ok      bool
	}{
		{"version 2 without home sections or template collections", 2, func(i *RestoreSetIndex, e *[]testEntry) {
			dropSection(i, e, SectionHomeSections)
			dropTemplates(i, e)
		}, true},
		{"version 1 without users either", 1, func(i *RestoreSetIndex, e *[]testEntry) {
			dropSection(i, e, SectionHomeSections)
			dropSection(i, e, SectionUsers)
			dropTemplates(i, e)
		}, true},
		{"version 9 without Live TV targets", 9, func(*RestoreSetIndex, *[]testEntry) {}, true},
		{"version 2 with home sections", 2, func(i *RestoreSetIndex, e *[]testEntry) { dropTemplates(i, e) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			index, entries := testRestoreSet()
			index.Version = c.version
			userCase(func(d *UserDocument) { d.Account.LiveTVTargets = nil })(&index, &entries)
			resyncDigests(&index, entries)
			c.edit(&index, &entries)
			if err := read(index, entries); (err == nil) != c.ok {
				t.Fatalf("read = %v, want ok %v", err, c.ok)
			}
		})
	}
}

// TestRestoreSetWithoutWatchPartyGuestPolicy: an account in a set from before
// hosts could be kept from inviting guests was allowed everything about it, so
// it restores instead of being refused as granted more here.
func TestRestoreSetWithoutWatchPartyGuestPolicy(t *testing.T) {
	var older EffectivePolicy
	if err := decodeStrict([]byte(`{"max_profiles":5}`), &older); err != nil {
		t.Fatal(err)
	}
	here := access.EffectiveUserPolicy{MaxProfiles: 5, WatchPartyGuestsAllowed: true}
	if wider := access.WiderThan(here, older.access()); len(wider) != 0 {
		t.Fatalf("this server grants more than the older set: %+v", wider)
	}
	blocked := effectivePolicyOf(access.EffectiveUserPolicy{MaxProfiles: 5})
	if wider := access.WiderThan(here, blocked.access()); len(wider) != 1 || wider[0].Field != "watch_party_guests_allowed" {
		t.Fatalf("a restriction in the set was lost: %+v", wider)
	}
}
