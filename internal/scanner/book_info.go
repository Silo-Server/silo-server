package scanner

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	textunicode "golang.org/x/text/encoding/unicode"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/lang"
)

// This file reads what a book's info files say: OPF documents, as Calibre
// writes them, and Audiobookshelf's metadata.json. book_info_files.go decides
// which files apply to a book. See docs/architecture/audiobook-metadata.md,
// "Info files".

const (
	// maxBookInfoEntries bounds the elements, the attributes and the list entries of
	// one info file. Decoded, each takes up to 200 bytes however short it is, and
	// ebooks are read in parallel.
	maxBookInfoEntries = 50_000
	// maxBookInfoGenres bounds the genres read from one info file. Credits are
	// bounded as an audiobook tag's are.
	maxBookInfoGenres = 50
	// maxBookTextLen bounds, in bytes, a title, name or key: these are
	// indexed, and a PostgreSQL B-tree entry holds about 2,700 bytes.
	maxBookTextLen = 2000
	// maxBookLanguageLen is more than any language name or tag needs. Parsing a
	// tag of a megabyte takes seconds.
	maxBookLanguageLen = 64
	// maxBookDescriptionLen keeps a description within what the full-text
	// index takes.
	maxBookDescriptionLen = 200_000
)

// bookInfo is a book's metadata from one source: its info files, or an
// audiobook's tags. An empty field says nothing.
type bookInfo struct {
	Title       string   `json:"title,omitempty"`
	Authors     []string `json:"authors,omitempty"`
	Narrators   []string `json:"narrators,omitempty"`
	Description string   `json:"description,omitempty"`
	Publisher   string   `json:"publisher,omitempty"`
	// Date is the published date as written; an info file's is YYYY-MM-DD or
	// YYYY. Year is its year.
	Date        string   `json:"date,omitempty"`
	Year        int      `json:"year,omitempty"`
	Language    string   `json:"language,omitempty"`
	ISBN        string   `json:"isbn,omitempty"`
	ASIN        string   `json:"asin,omitempty"`
	Series      string   `json:"series,omitempty"`
	SeriesIndex string   `json:"series_index,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	// WorkIDs are the work ids named, by bookid work key.
	WorkIDs map[string]string `json:"work_ids,omitempty"`
}

// fill takes from other, a less trusted source, each field i leaves empty. A
// date moves with its year. A series position is taken only for the same
// series, and a fuller date only for the same year.
func (i *bookInfo) fill(other bookInfo) {
	fillText := func(field *string, value string) {
		if strings.TrimSpace(*field) == "" {
			*field = value
		}
	}
	fillList := func(field *[]string, values []string) {
		if len(*field) == 0 {
			*field = slices.Clone(values)
		}
	}
	switch {
	case strings.TrimSpace(i.Series) == "":
		i.Series, i.SeriesIndex = other.Series, other.SeriesIndex
	case strings.TrimSpace(i.SeriesIndex) == "" && strings.EqualFold(strings.TrimSpace(i.Series), strings.TrimSpace(other.Series)):
		i.SeriesIndex = other.SeriesIndex
	}
	switch {
	case i.Date == "" && i.Year == 0:
		i.Date, i.Year = other.Date, other.Year
	case len(i.Date) == len("2006") && strings.HasPrefix(other.Date, i.Date):
		i.Date = other.Date
	}
	fillText(&i.Title, other.Title)
	fillList(&i.Authors, other.Authors)
	fillList(&i.Narrators, other.Narrators)
	fillText(&i.Description, other.Description)
	fillText(&i.Publisher, other.Publisher)
	fillText(&i.Language, other.Language)
	fillText(&i.ISBN, other.ISBN)
	fillText(&i.ASIN, other.ASIN)
	fillList(&i.Genres, other.Genres)
	i.WorkIDs = fillWorkIDs(i.WorkIDs, other.WorkIDs)
}

// fillWorkIDs is ids with the keys it lacks taken from other.
func fillWorkIDs(ids, other map[string]string) map[string]string {
	if len(other) == 0 {
		return ids
	}
	merged := maps.Clone(other)
	maps.Copy(merged, ids)
	return merged
}

// normalize brings the language to its two-letter code and empties a language
// that is none, as well as each value PostgreSQL would refuse. The next source
// supplies an emptied field, and the book is not lost.
func (i *bookInfo) normalize() {
	if len(i.Language) > maxBookLanguageLen {
		i.Language = ""
	}
	i.Language = lang.PrimaryLanguage(lang.RegisteredTag(i.Language))
	storable := func(value string, limit int) string {
		value = strings.ToValidUTF8(strings.ReplaceAll(value, "\x00", ""), "")
		if len(value) > limit {
			return ""
		}
		return value
	}
	i.Description = storable(i.Description, maxBookDescriptionLen)
	for _, field := range []*string{&i.Title, &i.Publisher, &i.Date, &i.ISBN, &i.ASIN, &i.Series, &i.SeriesIndex} {
		*field = storable(*field, maxBookTextLen)
	}
	for _, list := range []*[]string{&i.Authors, &i.Narrators, &i.Genres} {
		var kept []string
		for _, value := range *list {
			if value = storable(value, maxBookTextLen); value != "" {
				kept = append(kept, value)
			}
		}
		*list = kept
	}
}

// calibreUnknown is what Calibre writes for a missing author or title: its
// "Unknown" in the language of its interface, from its translation files.
var calibreUnknown = strings.Split("unknown|unbekannt|inconnu(e)|desconocido|sconosciuto|desconhecido|desconegut|descoñecido|ezezaguna|"+
	"onbekend|nieznany|неизвестный|неизвестно|невідомий|непознато|okänd|ukendt|ukjent|óþekkt|tuntematon|tundmatu|nežinoma|nezināms|"+
	"neznámý|neznáme|nepoznat|neznano|ismeretlen|necunoscut|bilinmiyor|άγνωστο|לא ידוע|مجهول|ناشناخته|अज्ञात|không xác định|tidak diketahui|"+
	"不明|未知|알 수 없음", "|")

func isCalibreUnknown(value string) bool {
	return slices.Contains(calibreUnknown, strings.ToLower(strings.TrimSpace(value)))
}

var bookInfoASINRE = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// clean makes an info file's values fit to store: no control characters or
// markup, no blank or repeated names, and only well-formed identifiers.
func (i *bookInfo) clean() {
	names := func(values []string) []string {
		values = uniqueTrimmedStrings(scrubEbookMetadataTexts(values))
		values = slices.DeleteFunc(values, func(name string) bool { return len(name) > maxAudiobookCreditNameLen })
		return values[:min(len(values), maxAudiobookCreditsPerRole)]
	}
	i.Title = scrubEbookMetadataText(i.Title)
	i.Authors, i.Narrators = names(i.Authors), names(i.Narrators)
	i.Description = scrubEbookMetadataText(cleanEbookDescription(i.Description))
	i.Publisher = scrubEbookMetadataText(i.Publisher)
	i.ISBN = normalizeEbookISBN(i.ISBN)
	if i.ASIN = strings.ToUpper(strings.TrimSpace(i.ASIN)); !bookInfoASINRE.MatchString(i.ASIN) {
		i.ASIN = ""
	}
	i.Series = scrubEbookMetadataText(i.Series)
	i.SeriesIndex = scrubEbookMetadataText(i.SeriesIndex)
	i.Genres = uniqueTrimmedStrings(scrubEbookMetadataTexts(i.Genres))
	i.Genres = i.Genres[:min(len(i.Genres), maxBookInfoGenres)]
	i.Authors = slices.DeleteFunc(i.Authors, isCalibreUnknown)
	if isCalibreUnknown(i.Title) {
		i.Title = "" // a book really called that has the title in its own tags too
	}
	i.normalize()
}

// setDate records a published date, keeping the precision it was written in:
// "2006" stays a year.
func (i *bookInfo) setDate(value string) bool {
	value = strings.TrimSpace(value)
	published, ok := parseEbookDate(value)
	if !ok {
		return false
	}
	i.Year, i.Date = published.Year(), published.Format("2006-01-02")
	if len(value) == len("2006") {
		i.Date = value
	}
	return true
}

// errBookInfoRejected marks an info file that is there but cannot be used
// until someone changes it: a symlink, too large, or not a valid document.
var errBookInfoRejected = errors.New("info file ignored")

// readBookInfoFile reads one info file. Its error wraps errBookInfoRejected
// for a file that is unusable as it stands, and is the I/O error otherwise.
func readBookInfoFile(path string) (bookInfo, error) {
	data, err := readBookInfoBytes(path)
	if err != nil {
		return bookInfo{}, err
	}
	parse := parseBookInfoOPF
	if strings.EqualFold(filepath.Ext(path), ".json") {
		parse = parseBookInfoJSON
	}
	info, err := parse(data)
	if err != nil {
		return bookInfo{}, fmt.Errorf("%w: %w", errBookInfoRejected, err)
	}
	info.clean()
	return info, nil
}

// readBookInfoBytes reads an info file of at most maxEPUBMetadataEntrySize
// bytes.
func readBookInfoBytes(path string) ([]byte, error) {
	file, err := openBookInfoFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxEPUBMetadataEntrySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxEPUBMetadataEntrySize {
		return nil, fmt.Errorf("%w: larger than %d bytes", errBookInfoRejected, maxEPUBMetadataEntrySize)
	}
	return data, nil
}

// checkBookInfoEntries refuses XML or JSON with more entries than any book needs,
// before it is decoded. An element holds a "<", an attribute a "=", and all but one
// entry of a list a ",".
func checkBookInfoEntries(data []byte) error {
	for _, mark := range []byte("<=,") {
		if bytes.Count(data, []byte{mark}) > maxBookInfoEntries {
			return fmt.Errorf("more than %d entries", maxBookInfoEntries)
		}
	}
	return nil
}

// opfMetadataLimiter passes on the tokens of an EPUB's package document and fails
// when its metadata holds more entries than any book needs. The manifest and spine
// around it list every file of the book, which can be many, and do not count.
type opfMetadataLimiter struct {
	decoder *xml.Decoder
	depth   int // of open elements, from the metadata element on
	entries int
}

func (l *opfMetadataLimiter) Token() (xml.Token, error) {
	token, err := l.decoder.RawToken()
	switch t := token.(type) {
	case xml.StartElement:
		if l.depth > 0 || t.Name.Local == "metadata" {
			l.depth++
			l.entries += 1 + len(t.Attr)
		}
	case xml.EndElement:
		l.depth = max(l.depth-1, 0)
	}
	if l.entries > maxBookInfoEntries {
		return nil, fmt.Errorf("more than %d entries", maxBookInfoEntries)
	}
	return token, err
}

// openBookInfoFile opens an info file. It never follows a symlink, so metadata
// cannot be read from outside the library root.
func openBookInfoFile(path string) (*os.File, error) {
	leafInfo, err := fspath.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !leafInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", errBookInfoRejected)
	}
	file, err := fspath.Open(path)
	if err != nil {
		return nil, err
	}
	// Opening follows symlinks, so a leaf swapped to one after the Lstat above
	// would be followed. Reject unless this is the file Lstat inspected.
	info, err := file.Stat()
	if err == nil && !fspath.SameFile(leafInfo, info) {
		err = fmt.Errorf("%w: not a regular file", errBookInfoRejected)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// bookInfoText returns an info file's text as UTF-8 without a byte order
// mark. Text that is neither UTF-16 nor valid UTF-8 is read as Windows-1252.
func bookInfoText(data []byte) []byte {
	decode := func(enc encoding.Encoding) []byte {
		if decoded, err := enc.NewDecoder().Bytes(data); err == nil {
			return decoded
		}
		return data
	}
	switch {
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		data = data[3:]
	case hasUTF16Order(data, 0xff, 0xfe):
		return decode(textunicode.UTF16(textunicode.LittleEndian, textunicode.UseBOM))
	case hasUTF16Order(data, 0xfe, 0xff):
		return decode(textunicode.UTF16(textunicode.BigEndian, textunicode.UseBOM))
	}
	if utf8.Valid(data) {
		return data
	}
	return decode(charmap.Windows1252)
}

// hasUTF16Order reports whether data starts with the byte order mark first,
// second, or with an ASCII character in that byte order, as a document
// written without the mark does.
func hasUTF16Order(data []byte, first, second byte) bool {
	if len(data) < 2 {
		return false
	}
	if data[0] == first && data[1] == second {
		return true
	}
	if first == 0xff { // little endian
		return data[0] != 0 && data[1] == 0
	}
	return data[0] == 0 && data[1] != 0
}

var xmlEncodingRE = regexp.MustCompile(`^\s*<\?xml[^>]*?encoding\s*=\s*["']([^"']+)["']`)

// decodeBookInfoXML decodes an XML info file in the encoding its bytes show.
// Only a declared single-byte or East Asian encoding has to be believed: a
// file saved as UTF-8 often still declares UTF-16.
func decodeBookInfoXML(data []byte, v any) error {
	charsetReader := func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	declared := ""
	if m := xmlEncodingRE.FindSubmatch(data); m != nil {
		declared = strings.ToLower(strings.TrimSpace(string(m[1])))
	}
	if declared == "" || strings.HasPrefix(declared, "utf") || strings.HasPrefix(declared, "ucs") {
		data = bookInfoText(data)
	} else {
		charsetReader = ebookXMLCharsetReader
	}
	if err := checkBookInfoEntries(data); err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(normalizeEbookXMLVersion(data)))
	decoder.CharsetReader = charsetReader
	decoder.Entity = xml.HTMLEntity
	return decoder.Decode(v)
}

// opfPackage is an OPF document's metadata. Names match whatever namespace
// prefix they carry, or none.
type opfPackage struct {
	XMLName  xml.Name
	Metadata struct {
		Titles       []string        `xml:"title"`
		Creators     []opfCreator    `xml:"creator"`
		Contributors []opfCreator    `xml:"contributor"`
		Identifiers  []opfIdentifier `xml:"identifier"`
		Publishers   []string        `xml:"publisher"`
		Dates        []string        `xml:"date"`
		Languages    []string        `xml:"language"`
		Subjects     []string        `xml:"subject"`
		Descriptions []string        `xml:"description"`
		Meta         []opfMeta       `xml:"meta"`
	} `xml:"metadata"`
}

type opfCreator struct {
	ID   string `xml:"id,attr"`
	Role string `xml:"role,attr"`
	Name string `xml:",chardata"`
}

type opfIdentifier struct {
	Scheme string `xml:"scheme,attr"`
	Value  string `xml:",chardata"`
}

type opfMeta struct {
	ID       string `xml:"id,attr"`
	Name     string `xml:"name,attr"`
	Property string `xml:"property,attr"`
	Refines  string `xml:"refines,attr"`
	Content  string `xml:"content,attr"`
	Value    string `xml:",chardata"`
}

// key is the meta's name (OPF 2) or property (OPF 3) in lower case.
func (m opfMeta) key() string {
	return strings.ToLower(strings.TrimSpace(firstNonEmpty(m.Name, m.Property)))
}

func (m opfMeta) value() string {
	return strings.TrimSpace(firstNonEmpty(m.Content, m.Value))
}

var opfSchemePrefixRE = regexp.MustCompile(`(?s)^([A-Za-z][A-Za-z0-9_-]*):(.*)$`)

// schemeValue splits an identifier into its scheme, in lower case, and value.
// Calibre writes the scheme as an attribute in OPF 2 (opf:scheme="OPENLIBRARY")
// and before the value in OPF 3 ("openlibrary:OL45804W"); "urn:isbn:" is the
// same with a prefix. A web address has the scheme "".
func (id opfIdentifier) schemeValue() (scheme, value string) {
	scheme, value = strings.ToLower(strings.TrimSpace(id.Scheme)), strings.TrimSpace(id.Value)
	if scheme != "" {
		return scheme, value
	}
	if len(value) > 4 && strings.EqualFold(value[:4], "urn:") {
		value = value[4:]
	}
	if m := opfSchemePrefixRE.FindStringSubmatch(value); m != nil && !strings.HasPrefix(m[2], "//") {
		return strings.ToLower(m[1]), strings.TrimSpace(m[2])
	}
	return "", value
}

// opfWorkIDs returns the work ids among an OPF document's identifiers.
// OpenLibrary's scheme also names editions, which OpenLibraryWork refuses.
// Calibre's Hardcover plugin writes the book's slug as "hardcover" and its id
// as "hardcover-id"; a slug can be a number ("1984"), so "hardcover" counts
// only when no slug repeats it.
func opfWorkIDs(identifiers []opfIdentifier) map[string]string {
	ids := make(map[string]string)
	hardcover := make(map[string]string)
	for _, identifier := range identifiers {
		scheme, value := identifier.schemeValue()
		switch scheme = strings.ReplaceAll(scheme, "_", "-"); scheme {
		case "", "openlibrary", "openlibrary-work":
			if id, ok := bookid.OpenLibraryWork(value); ok && ids[bookid.KeyOpenLibraryWork] == "" {
				ids[bookid.KeyOpenLibraryWork] = id
			}
		case "hardcover", "hardcover-id", "hardcover-slug":
			if hardcover[scheme] == "" {
				hardcover[scheme] = value
			}
		}
	}
	if id, ok := bookid.HardcoverBook(hardcover["hardcover-id"]); ok {
		ids[bookid.KeyHardcover] = id
	} else if id, ok := bookid.HardcoverBook(hardcover["hardcover"]); ok && hardcover["hardcover-slug"] != id {
		ids[bookid.KeyHardcover] = id
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// parseBookInfoOPF reads an OPF info file.
func parseBookInfoOPF(data []byte) (bookInfo, error) {
	var info bookInfo
	var opf opfPackage
	if err := decodeBookInfoXML(data, &opf); err != nil {
		return info, err
	}
	if !strings.EqualFold(opf.XMLName.Local, "package") {
		return info, fmt.Errorf("not an OPF package: <%s>", opf.XMLName.Local)
	}
	meta := &opf.Metadata
	info.Title = firstNonEmpty(meta.Titles...)
	info.Authors, info.Narrators = opfCredits(&opf)
	info.Description = firstNonEmpty(meta.Descriptions...)
	info.Publisher = firstNonEmpty(meta.Publishers...)
	info.Language = firstNonEmpty(meta.Languages...)
	info.Genres = meta.Subjects
	info.Series, info.SeriesIndex = opfSeries(meta.Meta)
	info.WorkIDs = opfWorkIDs(meta.Identifiers)
	for _, date := range meta.Dates {
		if info.setDate(date) {
			break
		}
	}
	for _, identifier := range meta.Identifiers {
		scheme, value := identifier.schemeValue()
		switch {
		case scheme == "asin":
			info.ASIN = firstNonEmpty(info.ASIN, value)
		case strings.Contains(scheme, "isbn"), scheme == "" && !strings.Contains(value, "://"):
			info.ISBN = firstNonEmpty(info.ISBN, normalizeEbookISBN(value))
		}
	}
	for _, m := range meta.Meta {
		switch m.key() {
		case "calibre:isbn", "isbn", "schema:isbn":
			info.ISBN = firstNonEmpty(info.ISBN, normalizeEbookISBN(m.value()))
		}
	}
	return info, nil
}

// opfCredits reads the authors and narrators. A creator without a role is an
// author; when no creator is one, as in an anthology that names its editor,
// every creator but a narrator is. Narrators are also read from contributors
// and from a Calibre custom column named #narrators, as in Audiobookshelf.
func opfCredits(opf *opfPackage) (authors, narrators []string) {
	roles := make(map[string]string)
	for _, m := range opf.Metadata.Meta {
		if m.key() == "role" && strings.HasPrefix(m.Refines, "#") {
			roles[m.Refines[1:]] = m.value()
		}
	}
	role := func(c opfCreator) string {
		if refined := roles[c.ID]; c.ID != "" && refined != "" {
			return strings.ToLower(refined)
		}
		return strings.ToLower(strings.TrimSpace(c.Role))
	}
	var others []string
	for _, c := range opf.Metadata.Creators {
		switch role(c) {
		case "", "aut":
			authors = append(authors, c.Name)
		case "nrt":
			narrators = append(narrators, c.Name)
		default:
			others = append(others, c.Name)
		}
	}
	for _, c := range opf.Metadata.Contributors {
		if role(c) == "nrt" {
			narrators = append(narrators, c.Name)
		}
	}
	if len(uniqueTrimmedStrings(authors)) == 0 {
		authors = others
	}
	if len(uniqueTrimmedStrings(narrators)) > 0 {
		return authors, narrators
	}
	for _, m := range opf.Metadata.Meta {
		if key := m.key(); key != "calibre:user_metadata:#narrators" && key != "calibre:user_metadata:#narrator" {
			continue
		}
		// The document's own check does not see a comma written as "&#44;".
		value := []byte(m.value())
		var column map[string]json.RawMessage
		if checkBookInfoEntries(value) == nil && json.Unmarshal(value, &column) == nil {
			return authors, jsonStrings(column["#value#"])
		}
	}
	return authors, nil
}

// opfSeries reads the first series, since a book is in one, with its position:
// Calibre's calibre:series and calibre:series_index, else an OPF 3 collection
// that is not a set.
func opfSeries(meta []opfMeta) (series, index string) {
	for i, m := range meta {
		if m.key() != "calibre:series" || m.value() == "" {
			continue
		}
		// With several series, each one's position follows it.
		if i+1 < len(meta) && meta[i+1].key() == "calibre:series_index" {
			return m.value(), meta[i+1].value()
		}
		for _, other := range meta {
			if other.key() == "calibre:series_index" {
				return m.value(), other.value()
			}
		}
		return m.value(), ""
	}
	kinds, positions := make(map[string]string), make(map[string]string) // by "#" and the collection's id
	for _, m := range meta {
		switch m.key() {
		case "collection-type":
			kinds[m.Refines] = strings.ToLower(m.value())
		case "group-position":
			positions[m.Refines] = m.value()
		}
	}
	for _, m := range meta {
		if m.key() != "belongs-to-collection" || m.value() == "" {
			continue
		}
		kind, position := "", ""
		if m.ID != "" {
			kind, position = kinds["#"+m.ID], positions["#"+m.ID]
		}
		if kind == "" || kind == "series" {
			return m.value(), position
		}
	}
	return "", ""
}

// bookInfoSeriesRE splits Audiobookshelf's "Series Name #1.5". The position is
// what follows the last " #", without spaces.
var bookInfoSeriesRE = regexp.MustCompile(`^(.*\S)\s+#([^#\s]+)$`)

// parseBookInfoJSON reads Audiobookshelf's metadata.json. Older versions nest
// the book's fields under "metadata"; those win over the same key beside it. A
// key with a value of another type is left out, as in Audiobookshelf. Its
// chapters, tags, subtitle, explicit and abridged are not read.
func parseBookInfoJSON(data []byte) (bookInfo, error) {
	var info bookInfo
	data = bookInfoText(data)
	if err := checkBookInfoEntries(data); err != nil {
		return info, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return info, err
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(fields["metadata"], &nested) == nil {
		maps.Copy(fields, nested)
	}
	info.Title = jsonString(fields["title"])
	info.Authors = jsonStrings(fields["authors"])
	info.Narrators = jsonStrings(fields["narrators"])
	info.Description = jsonString(fields["description"])
	info.Publisher = jsonString(fields["publisher"])
	info.Language = jsonString(fields["language"])
	info.ISBN = jsonString(fields["isbn"])
	info.ASIN = jsonString(fields["asin"])
	info.Genres = jsonStrings(fields["genres"])
	for _, series := range jsonStrings(fields["series"]) {
		if series = strings.TrimSpace(series); series == "" {
			continue
		}
		info.Series = series
		if m := bookInfoSeriesRE.FindStringSubmatch(series); m != nil {
			info.Series, info.SeriesIndex = m[1], m[2]
		}
		break
	}
	info.setDate(jsonString(fields["publishedDate"]))
	// Editing the year in Audiobookshelf leaves its date as it was.
	if year := jsonString(fields["publishedYear"]); year != "" && year != strconv.Itoa(info.Year) {
		info.setDate(year)
	}
	return info, nil
}

// jsonString returns a JSON string or number as text, or "" for any other
// value.
func jsonString(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
}

// jsonStrings returns the strings of a JSON list, or a lone string as a list
// of one.
func jsonStrings(raw json.RawMessage) []string {
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		values = []json.RawMessage{raw}
	}
	var out []string
	for _, value := range values {
		if text := jsonString(value); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// isBookInfoUnreadable reports whether err says nothing about what the file
// holds: it is neither gone nor rejected, but cannot be read now.
func isBookInfoUnreadable(err error) bool {
	return err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errBookInfoRejected)
}
