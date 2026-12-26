package epg

import (
	"encoding/json"
	"slices"
	"strings"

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
}

// fieldsOf is f, or nil when it says nothing.
func fieldsOf(f guideFields) *guideFields {
	if f.Year == 0 && !f.IsPremiere && !f.PreviouslyShown && f.StarRating == "" && f.Language == "" && len(f.Credits) == 0 &&
		len(f.ExternalIDs) == 0 && f.Icon == "" && f.IconCiphertext == "" {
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
// image by its address, not by its ciphertext.
func sameFields(a, b guideFields) bool {
	return a.Year == b.Year && a.IsPremiere == b.IsPremiere && a.PreviouslyShown == b.PreviouslyShown && a.StarRating == b.StarRating &&
		a.Language == b.Language && slices.Equal(a.Credits, b.Credits) && slices.Equal(a.ExternalIDs, b.ExternalIDs) && a.Icon == b.Icon
}

// The credits and external ids a row stores, as JSON: credits a list of
// {"role", "name"}, external ids an object by system.
type storedCredit struct {
	Role string `json:"role"`
	Name string `json:"name"`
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
