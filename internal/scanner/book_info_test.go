package scanner

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	textunicode "golang.org/x/text/encoding/unicode"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// calibreOPF is a metadata.opf laid out as Calibre writes one.
const calibreOPF = `<?xml version='1.0' encoding='utf-8'?>
<package xmlns="http://www.idpf.org/2007/opf" unique-identifier="uuid_id" version="2.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
    <dc:identifier opf:scheme="calibre" id="calibre_id">9780306406</dc:identifier>
    <dc:identifier opf:scheme="uuid" id="uuid_id">0c6d1c5e-1f0b-4c62-9780-306406157000</dc:identifier>
    <dc:title>Persuasion</dc:title>
    <dc:creator opf:file-as="Austen, Jane" opf:role="aut">Jane Austen</dc:creator>
    <dc:creator opf:file-as="Poe, Ed" opf:role="aut">Ed Poe</dc:creator>
    <dc:creator opf:role="ill">Ivy Lustrator</dc:creator>
    <dc:contributor opf:file-as="calibre" opf:role="bkp">calibre (7.0)</dc:contributor>
    <dc:date>1817-12-20T00:00:00+00:00</dc:date>
    <dc:description>&lt;p&gt;Anne &amp;amp; Wentworth.&lt;/p&gt;</dc:description>
    <dc:publisher>John Murray</dc:publisher>
    <dc:identifier opf:scheme="ISBN">9780306406157</dc:identifier>
    <dc:identifier opf:scheme="AMAZON">0306406152</dc:identifier>
    <dc:identifier opf:scheme="OPENLIBRARY">OL66534W</dc:identifier>
    <dc:identifier opf:scheme="HARDCOVER">1984</dc:identifier>
    <dc:identifier opf:scheme="HARDCOVER-SLUG">1984</dc:identifier>
    <dc:identifier opf:scheme="HARDCOVER-EDITION">55</dc:identifier>
    <dc:language>eng</dc:language>
    <dc:subject>Romance</dc:subject>
    <dc:subject>Classics</dc:subject>
    <meta name="calibre:series" content="Austen Novels"/>
    <meta name="calibre:series_index" content="6.5"/>
  </metadata>
</package>`

func TestParseBookInfo(t *testing.T) {
	persuasion := bookInfo{
		Title: "Persuasion", Authors: []string{"Jane Austen", "Ed Poe"}, Description: "Anne & Wentworth.",
		Publisher: "John Murray", Date: "1817-12-20", Year: 1817, Language: "en", ISBN: "9780306406157",
		Series: "Austen Novels", SeriesIndex: "6.5", Genres: []string{"Romance", "Classics"},
		WorkIDs: map[string]string{bookid.KeyOpenLibraryWork: "OL66534W"},
	}
	utf16, err := textunicode.UTF16(textunicode.LittleEndian, textunicode.UseBOM).NewEncoder().String(calibreOPF)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file, text string
		want             bookInfo
	}{
		{"calibre", "metadata.opf", calibreOPF, persuasion},
		{"utf-16 declaring utf-8", "metadata.opf", utf16, persuasion},
		// Every element prefixed, as xml.etree writes a document.
		{"namespace prefixes", "metadata.opf", `<ns0:package xmlns:ns0="http://www.idpf.org/2007/opf" xmlns:ns1="http://purl.org/dc/elements/1.1/"><ns0:metadata>
			<ns1:title>Emma</ns1:title><ns1:creator ns0:role="nrt">Juliet Stevenson</ns1:creator><ns1:creator>Jane Austen</ns1:creator>
			<ns0:meta name="calibre:series" content="Austen Novels"/></ns0:metadata></ns0:package>`,
			bookInfo{Title: "Emma", Authors: []string{"Jane Austen"}, Narrators: []string{"Juliet Stevenson"}, Series: "Austen Novels"}},
		// No namespaces, Latin-1 bytes without a declaration, blank values, no
		// date, and an OpenLibrary edition instead of a work.
		{"no namespaces", "metadata.opf", "<package><metadata><title>\xc9mile</title><creator> </creator><publisher/><date>0101-01-01T00:00:00+00:00</date>" +
			`<identifier>openlibrary:OL7353617M</identifier><identifier>hardcover-id:42</identifier><identifier>urn:isbn:0306406152</identifier></metadata></package>`,
			bookInfo{Title: "Émile", ISBN: "9780306406157", WorkIDs: map[string]string{bookid.KeyHardcover: "42"}}},
		{"audiobookshelf", "metadata.json", "\xef\xbb\xbf" + `{"tags":["x"],"chapters":[],"title":"Emma","subtitle":null,"authors":["Jane Austen","Ed Poe",""],
			"narrators":["Juliet Stevenson"],"series":["Austen Novels #1.5","Other #2"],"genres":["Romance"],"publishedYear":"1815","publishedDate":null,
			"publisher":"","description":"<p>Handsome, clever.</p>","isbn":"978-0-306-40615-7","asin":"b0036I54I6","language":["en"],"explicit":false}`,
			bookInfo{Title: "Emma", Authors: []string{"Jane Austen", "Ed Poe"}, Narrators: []string{"Juliet Stevenson"}, Series: "Austen Novels", SeriesIndex: "1.5",
				Genres: []string{"Romance"}, Date: "1815", Year: 1815, Description: "Handsome, clever.", ISBN: "9780306406157", ASIN: "B0036I54I6"}},
		{"older audiobookshelf", "metadata.json", `{"tags":[],"metadata":{"title":"Emma","authors":["Jane Austen"],"series":["Austen #C# Novels"],"publishedYear":1815}}`,
			bookInfo{Title: "Emma", Authors: []string{"Jane Austen"}, Series: "Austen #C# Novels", Date: "1815", Year: 1815}},
		{"calibre without metadata", "metadata.opf", `<package><metadata><title>Unbekannt</title><creator role="aut">Unbekannt</creator>
			<date>0101-01-01T00:00:00+00:00</date><language>C</language><publisher>Press</publisher></metadata></package>`,
			bookInfo{Publisher: "Press"}},
		{"year zero", "metadata.json", `{"title":"Emma","authors":["Unknown","Jane Austen"],"publishedYear":"0000","language":"und"}`,
			bookInfo{Title: "Emma", Authors: []string{"Jane Austen"}}},
		{"language names", "metadata.json", `{"title":"Emma","language":"English"}`, bookInfo{Title: "Emma", Language: "en"}},
		{"language too long to parse", "metadata.json", `{"title":"Emma","language":"en-abcde-fghij-klmno-pqrst-uvwxy-bcdef-ghijk-lmnop-qrstu-vwxyz-cdefg"}`, bookInfo{Title: "Emma"}},
		{"no language", "metadata.json", `{"title":"Emma","language":"Unabridged"}`, bookInfo{Title: "Emma"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			writeTestFile(t, path, tc.text)
			got, err := readBookInfoFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, list := range []*[]string{&got.Authors, &got.Narrators, &got.Genres} {
				if len(*list) == 0 {
					*list = nil
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// An info file is never read through a symlink, which could reach outside the
// library, nor past the size limit. One with a million short elements, attributes
// or list entries is within that limit, but would take hundreds of megabytes to
// decode.
func TestReadBookInfoFileRejects(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.opf")
	writeTestFile(t, outside, calibreOPF)
	link := filepath.Join(dir, "metadata.opf")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.opf")
	writeTestFile(t, large, calibreOPF+strings.Repeat(" ", maxEPUBMetadataEntrySize))
	withMeta := func(name, meta string) string {
		path := filepath.Join(dir, name)
		writeTestFile(t, path, strings.Replace(calibreOPF, "</metadata>", meta+"</metadata>", 1))
		return path
	}
	elements := withMeta("elements.opf", strings.Repeat("<meta/>", maxBookInfoEntries))
	attributes := withMeta("attributes.opf", "<meta"+strings.Repeat(` a=""`, maxBookInfoEntries)+"/>")
	entries := filepath.Join(dir, "entries.json")
	writeTestFile(t, entries, `{"title":"Persuasion","genres":[0`+strings.Repeat(",0", maxBookInfoEntries+1)+`]}`)
	for _, path := range []string{link, large, elements, attributes, entries} {
		if info, err := readBookInfoFile(path); !errors.Is(err, errBookInfoRejected) {
			t.Errorf("%s: read %+v, error %v; want it rejected", filepath.Base(path), info, err)
		}
	}
	column := withMeta("column.opf", `<meta name="calibre:user_metadata:#narrators" content="{&quot;#value#&quot;:[&quot;Nora&quot;`+
		strings.Repeat("&#44;0", maxBookInfoEntries+1)+`]}"/>`)
	if info, err := readBookInfoFile(column); err != nil || len(info.Narrators) != 0 {
		t.Errorf("crowded column: read narrators %q, error %v; want it left out", info.Narrators, err)
	}

	// The document inside an EPUB has the same limit, but its list of files does not count.
	for _, tc := range []struct {
		name, end string // what stands in place of the metadata's end
		fails     bool
	}{
		{"many files", "</metadata><manifest>" + strings.Repeat("<item/>", maxBookInfoEntries) + "</manifest>", false},
		{"crowded metadata", strings.Repeat("<meta/>", maxBookInfoEntries) + "</metadata>", true},
		{"crowded element", "<meta" + strings.Repeat(` a=""`, maxBookInfoEntries+1) + "/></metadata>", true},
		{"second metadata, never closed", "</metadata><é:metadata>" + strings.Repeat("<meta/>", maxBookInfoEntries), true},
	} {
		var book parsedEbook
		err := parseEPUBOPFMetadata([]byte(strings.Replace(calibreOPF, "</metadata>", tc.end, 1)), &book)
		if tc.fails != (err != nil && strings.Contains(err.Error(), "more than")) || !tc.fails && book.Title != "Persuasion" {
			t.Errorf("EPUB with %s: title %q, error %v", tc.name, book.Title, err)
		}
	}
}

// What the files say changes a field only when it changed since the last read,
// and never one an admin locked. A value they stop giving goes only when the
// item still shows it.
func TestApplyBookInfoToItem(t *testing.T) {
	stored := func(locks ...int) *models.MediaItem {
		date := "1999-05-06"
		return &models.MediaItem{Title: "The Old", SortTitle: "Old, The", Overview: "Stored", OriginalLanguage: "fr", Genres: []string{"Old", "Mine"},
			Studios: []string{"Old House"}, Year: 1999, ReleaseDate: &date, LockedFields: locks}
	}
	old := bookInfo{Title: "The Old", Description: "Stored", Language: "fr", Genres: []string{"Old"}, Publisher: "Old House", Date: "1999-05-06", Year: 1999}
	allLocks := []int{lockedFieldName, lockedFieldOverview, lockedFieldGenres, lockedFieldStudios, lockedFieldReleaseDates, lockedFieldLanguage}
	for _, tc := range []struct {
		name  string
		locks []int
		info  bookInfo
		want  *models.MediaItem
	}{
		{"locked, new values", allLocks, bookInfo{Title: "New", Description: "New", Language: "en", Genres: []string{"New"}, Publisher: "New House", Date: "2001", Year: 2001}, stored(allLocks...)},
		{"locked, values gone", allLocks, bookInfo{}, stored(allLocks...)},
		{"new values", nil, bookInfo{Title: "A New", Description: "New", Genres: []string{"New"}, Date: "2001", Year: 2001},
			&models.MediaItem{Title: "A New", SortTitle: "New, A", Overview: "New", Genres: []string{"New"}, Studios: []string{}, Year: 2001, ReleaseDate: new("2001-01-01")}},
		{"values gone, one of them edited", nil, bookInfo{Title: "The Old"},
			&models.MediaItem{Title: "The Old", SortTitle: "Old, The", Genres: []string{"Old", "Mine"}, Studios: []string{}}},
	} {
		item := stored(tc.locks...)
		applyBookInfoToItem(item, tc.info, old)
		if !reflect.DeepEqual(item, tc.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, item, tc.want)
		}
	}

	// The first read of an ebook fills empty fields, but not a locked one.
	item := &models.MediaItem{LockedFields: []int{lockedFieldLanguage}}
	if applyEbookToMediaItem(item, &parsedEbook{Title: "Title", Language: "fr"}); item.Title != "Title" || item.OriginalLanguage != "" {
		t.Errorf("first read gave title %q and the locked language %q, want only the title", item.Title, item.OriginalLanguage)
	}
}
