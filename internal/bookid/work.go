package bookid

import (
	"regexp"
	"strings"
)

// Work-level identifier keys. A value under one of them names the book an
// edition belongs to, not the edition itself, so every edition of a book can
// hold the same value. For audiobook and ebook items they are kept out of
// media_item_provider_ids, where a value names one item, and stored as
// claims in media_item_work_ids.
const (
	KeyOpenLibraryWork = "openlibrary_work"
	KeyHardcover       = "hardcover"
)

// Evidence values: how a plugin reached a work from the edition it returned.
const (
	EvidenceISBN        = "isbn"
	EvidenceTitleAuthor = "title_author"
	EvidenceUnknown     = "unknown"
)

// SourceFile is the source of a claim read from the book's own files: an info
// file, an embedded identifier, or a tag in its folder or file name.
// EvidenceFile is the evidence such a claim carries. Only the scanner writes
// them; a metadata answer never replaces or deletes the claim.
const (
	SourceFile   = "file"
	EvidenceFile = "file"
)

// catalogWorkKeys maps the catalog a plugin names in work_lookup_failed, when
// it could not ask that catalog, to the work key the catalog supplies.
var catalogWorkKeys = map[string]string{
	"openlibrary": KeyOpenLibraryWork,
	"hardcover":   KeyHardcover,
}

// WorkKey returns provider folded to its stored form (trimmed, lower case)
// and whether that is a work-level key.
func WorkKey(provider string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(provider))
	return key, key == KeyOpenLibraryWork || key == KeyHardcover
}

var (
	openLibraryWorkRE = regexp.MustCompile(`(?i)^(?:(?:https?://)?(?:www\.)?openlibrary\.org)?(?:/?works/)?(OL[1-9][0-9]{0,11}W)(?:[/?#].*)?$`)
	hardcoverBookRE   = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)
	workTagRE         = regexp.MustCompile(`(?i)\s*\{(openlibrary|hardcover)-([^{}]*)\}`)
)

// OpenLibraryWork returns the OpenLibrary work id in raw, written as the id
// ("OL45804W") or its /works/ path or address, in the form "OL45804W". An
// edition ("OL...M") or author ("OL...A") key is not a work id.
func OpenLibraryWork(raw string) (string, bool) {
	m := openLibraryWorkRE.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return "", false
	}
	return strings.ToUpper(m[1]), true
}

// HardcoverBook returns the Hardcover book id in raw, which is a number. A
// slug ("the-hobbit") is not an id.
func HardcoverBook(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	return raw, hardcoverBookRE.MatchString(raw)
}

// CutWorkTags removes the work id tags from a folder or file name,
// "{openlibrary-OL45804W}" and "{hardcover-123}", and returns the ids they
// hold by work key. A tag whose value is not a work id is removed too. The
// first valid tag of a kind wins. A name that is only tags is returned whole,
// so it can still serve as a title.
func CutWorkTags(name string) (rest string, ids map[string]string) {
	for _, m := range workTagRE.FindAllStringSubmatch(name, -1) {
		key, parse := KeyHardcover, HardcoverBook
		if strings.EqualFold(m[1], "openlibrary") {
			key, parse = KeyOpenLibraryWork, OpenLibraryWork
		}
		id, ok := parse(m[2])
		if !ok || ids[key] != "" {
			continue
		}
		if ids == nil {
			ids = make(map[string]string)
		}
		ids[key] = id
	}
	if rest = strings.TrimSpace(workTagRE.ReplaceAllString(name, "")); rest == "" {
		rest = name
	}
	return rest, ids
}

// HasWorkIDs reports whether items of itemType keep work-level keys apart
// from their edition identifiers.
func HasWorkIDs(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "audiobook", "ebook":
		return true
	}
	return false
}

// WorkClaim is one work id a source returned for an item.
type WorkClaim struct {
	Provider   string
	ProviderID string
	Evidence   string
}

// WorkClaims is what one metadata answer said about an item's works. Source
// is the capability that answered. Claims holds the work ids it returned;
// LookupFailed the catalogs it could not ask, whose earlier claims from
// Source stand.
type WorkClaims struct {
	Source       string
	Claims       []WorkClaim
	LookupFailed []string
}

// KeptKeys returns the work keys whose claims from c.Source outlive an answer
// that left them out, because the catalog behind the key could not be asked.
func (c WorkClaims) KeptKeys() []string {
	var keys []string
	for _, catalog := range c.LookupFailed {
		if key, ok := catalogWorkKeys[catalog]; ok {
			keys = append(keys, key)
		}
	}
	return keys
}

// NormalizeEvidence returns evidence when it is a value a plugin may give, else
// EvidenceUnknown.
func NormalizeEvidence(evidence string) string {
	switch evidence = strings.ToLower(strings.TrimSpace(evidence)); evidence {
	case EvidenceISBN, EvidenceTitleAuthor:
		return evidence
	}
	return EvidenceUnknown
}

// SplitWorkIDs separates ids into edition identifiers and work ids (keyed by
// their stored form, values trimmed) for an item of itemType. For other item
// types every key is an edition identifier and work is nil. ids is not
// modified.
func SplitWorkIDs(itemType string, ids map[string]string) (edition, work map[string]string) {
	if !HasWorkIDs(itemType) {
		return ids, nil
	}
	edition = make(map[string]string, len(ids))
	for provider, value := range ids {
		key, isWork := WorkKey(provider)
		if !isWork {
			edition[provider] = value
			continue
		}
		if value = strings.TrimSpace(value); value != "" {
			if work == nil {
				work = make(map[string]string)
			}
			work[key] = value
		}
	}
	return edition, work
}
