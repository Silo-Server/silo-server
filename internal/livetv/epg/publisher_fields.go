package epg

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// guideFields is what a guide says of a program beyond its titles
// (livetv.GuideProgram).
type guideFields struct {
	Year                        int
	IsPremiere, PreviouslyShown bool
	StarRating, Language        string
	Credits                     []livetv.GuideCredit
	ExternalIDs                 []livetv.GuideExternalID
	// Icon is the image's address, in the clear, as the guide gave it or as
	// a publication decrypted it from the row; IconCiphertext is what the
	// row stores, and what is written.
	Icon           string
	IconCiphertext string
	// Images are the pictures the guide names by type, nil for none: a
	// publication holds a million of these, and most guides name none. As
	// More is, it is shared by a row's copies and changed by replacing it.
	Images *guideImages
	// Date is the guide's full date, YYYY-MM-DD.
	Date string
}

// guideImages are a program's typed pictures by address, encrypted as one
// JSON object, and ciphertext is what the row stores of them.
type guideImages struct {
	Still    string `json:"still,omitempty"`
	Backdrop string `json:"backdrop,omitempty"`
	Poster   string `json:"poster,omitempty"`
	// Saved is set while the program's images are kept under other addresses
	// than the guide gives now. A program whose icon alone moved has it with
	// no typed image.
	Saved *savedImages `json:"saved,omitempty"`

	ciphertext string
}

// savedImages are the addresses a program's images are kept under, each empty
// for one kept under its own, since the first of them moved at At (Unix
// seconds). Many guides give every picture a new address on each refresh:
// without this each would be downloaded again under every one of them.
type savedImages struct {
	Icon     string `json:"icon,omitempty"`
	Still    string `json:"still,omitempty"`
	Backdrop string `json:"backdrop,omitempty"`
	Poster   string `json:"poster,omitempty"`
	At       int64  `json:"at"`
}

// keepSavedFor is how long a moved image is kept under its first address. A
// picture that really changed shows within it, as one behind an address that
// stays does (channellogo.RefreshAfter).
const keepSavedFor = 7 * 24 * time.Hour

// keepSaved is r, which the guide gives in place of stored, with each image
// whose address moved kept under the one it has. same reports that nothing but
// addresses moved and every image is kept: a viewer sees no change. An image
// of another program is not kept, nor one kept for keepSavedFor. Guides title
// many films and matches alike ("Movie"), so the description, year, date and
// external ids tell programs apart as well.
func keepSaved(stored, r row, now time.Time) (out row, same bool) {
	before, after := stored.fields(), r.fields()
	if stored.Origin != r.Origin || stored.SourceID != r.SourceID || stored.Title != r.Title || stored.Subtitle != r.Subtitle ||
		!equalInt(stored.Season, r.Season) || !equalInt(stored.Episode, r.Episode) || stored.Description != r.Description ||
		before.Year != after.Year || before.Date != after.Date || !slices.Equal(before.ExternalIDs, after.ExternalIDs) {
		return r, false
	}
	var was, is guideImages
	if before.Images != nil {
		was = *before.Images
	}
	if after.Images != nil {
		is = *after.Images
	}
	saved := savedImages{At: now.Unix()}
	if was.Saved != nil {
		if now.Unix()-was.Saved.At >= int64(keepSavedFor/time.Second) {
			return r, false
		}
		saved = *was.Saved
	}
	same = true
	keep := func(savedAs *string, old, address string) {
		switch {
		case old == "" && address == "":
			*savedAs = ""
		case old == "" || address == "" || old == unreadableIcon:
			*savedAs, same = "", false
		default:
			if *savedAs == "" {
				*savedAs = old
			}
			if *savedAs == address {
				*savedAs = ""
			}
		}
	}
	keep(&saved.Icon, before.Icon, after.Icon)
	keep(&saved.Still, was.Still, is.Still)
	keep(&saved.Backdrop, was.Backdrop, is.Backdrop)
	keep(&saved.Poster, was.Poster, is.Poster)
	if saved != (savedImages{At: saved.At}) {
		is.Saved = &saved
	}
	if is != (guideImages{}) {
		r = r.with(func(f *guideFields) { f.Images = &is })
	}
	// Compared with the addresses as they were.
	asBefore := r.with(func(f *guideFields) { f.Icon, f.Images = before.Icon, before.Images })
	return r, same && sameRow(stored, asBefore)
}

// imagesOf is a guide's typed pictures, nil for none.
func imagesOf(images livetv.GuideImages) *guideImages {
	if images == (livetv.GuideImages{}) {
		return nil
	}
	return &guideImages{Still: images.Still.Reveal(), Backdrop: images.Backdrop.Reveal(), Poster: images.Poster.Reveal()}
}

// sameImages compares the addresses the guide gives, not ciphertext nor what
// the images are kept under.
func sameImages(a, b *guideImages) bool {
	return a.typed() == b.typed()
}

// typed are the typed pictures' addresses alone.
func (g *guideImages) typed() [3]string {
	if g == nil {
		return [3]string{}
	}
	return [3]string{g.Still, g.Backdrop, g.Poster}
}

// encode is "" for no pictures.
func (g *guideImages) encode() string {
	if g == nil {
		return ""
	}
	encoded, _ := json.Marshal(g) // strings always encode
	return string(encoded)
}

// fieldsOf is f, or nil when it says nothing.
func fieldsOf(f guideFields) *guideFields {
	if f.Year == 0 && !f.IsPremiere && !f.PreviouslyShown && f.StarRating == "" && f.Language == "" && len(f.Credits) == 0 &&
		len(f.ExternalIDs) == 0 && f.Icon == "" && f.IconCiphertext == "" &&
		f.Images == nil && f.Date == "" {
		return nil
	}
	return &f
}

// fields is what r's guide says beyond its titles, empty for none.
func (r row) fields() guideFields {
	if r.More == nil {
		return guideFields{}
	}
	return *r.More
}

// with is r with its fields changed by change, on a copy of them.
func (r row) with(change func(*guideFields)) row {
	f := r.fields()
	change(&f)
	r.More = fieldsOf(f)
	return r
}

// sameFields compares what two rows' guides say beyond their titles, the
// images by their addresses, not by their ciphertext.
func sameFields(a, b guideFields) bool {
	return a.Year == b.Year && a.IsPremiere == b.IsPremiere && a.PreviouslyShown == b.PreviouslyShown && a.StarRating == b.StarRating &&
		a.Language == b.Language && slices.Equal(a.Credits, b.Credits) && slices.Equal(a.ExternalIDs, b.ExternalIDs) && a.Icon == b.Icon &&
		sameImages(a.Images, b.Images) && a.Date == b.Date
}

// The credits and external ids a row stores, as JSON: credits a list of
// {"role", "name", "character"}, external ids an object by system.
type storedCredit struct {
	Role      string `json:"role"`
	Name      string `json:"name"`
	Character string `json:"character,omitempty"`
}

// An empty list or object is sent as "", and the row keeps the column's
// default: most rows (placeholders, guides without credits) cost no
// encoding here and no cast in the database.
func encodeCredits(credits []livetv.GuideCredit) string {
	if len(credits) == 0 {
		return ""
	}
	out := make([]storedCredit, len(credits))
	for i, c := range credits {
		out[i] = storedCredit(c)
	}
	encoded, _ := json.Marshal(out) // strings always encode
	return string(encoded)
}

func decodeCredits(data []byte) []livetv.GuideCredit {
	if len(data) == 0 {
		return nil
	}
	var stored []storedCredit
	if json.Unmarshal(data, &stored) != nil || len(stored) == 0 {
		return nil
	}
	out := make([]livetv.GuideCredit, len(stored))
	for i, c := range stored {
		out[i] = livetv.GuideCredit(c)
	}
	return out
}

func encodeExternalIDs(ids []livetv.GuideExternalID) string {
	if len(ids) == 0 {
		return ""
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		out[id.System] = id.ID
	}
	encoded, _ := json.Marshal(out) // strings always encode
	return string(encoded)
}

// decodeExternalIDs answers them by system, the order the parser keeps
// them in when it compares, so a row read back equals the one written.
func decodeExternalIDs(data []byte) []livetv.GuideExternalID {
	if len(data) == 0 {
		return nil
	}
	var stored map[string]string
	if json.Unmarshal(data, &stored) != nil || len(stored) == 0 {
		return nil
	}
	out := make([]livetv.GuideExternalID, 0, len(stored))
	for system, id := range stored {
		out = append(out, livetv.GuideExternalID{System: system, ID: id})
	}
	slices.SortFunc(out, func(a, b livetv.GuideExternalID) int { return strings.Compare(a.System, b.System) })
	return out
}
