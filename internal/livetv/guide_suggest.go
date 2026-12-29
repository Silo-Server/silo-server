package livetv

import (
	"cmp"
	"slices"
	"strings"
	"unsafe"
)

// GuideSuggestionReason says why a guide channel is offered to a lineup
// channel.
type GuideSuggestionReason string

const (
	// GuideSuggestedByID: the channel's guide id names the guide channel,
	// exactly or but for case, whatever the guide channel's names.
	GuideSuggestedByID GuideSuggestionReason = "guide_id"
	// GuideSuggestedBySameName: a name of the guide channel is the channel's
	// name, compared as NormalizeGuideName compares.
	GuideSuggestedBySameName GuideSuggestionReason = "same_name"
	// GuideSuggestedBySimilarName: a name of the guide channel resembles the
	// channel's by the rules matching keeps a channel on its id by.
	GuideSuggestedBySimilarName GuideSuggestionReason = "similar"
	// GuideSuggestedSharedID: the channel's guide id names the guide
	// channel, but matching would not keep the channel on it: the id is
	// stamped onto unrelated channels (the channel is shared_id on that
	// guide source), the guide declared it for unrelated channels, or the
	// channel's name resembles only its stray declarations. It is shown,
	// last, so the administrator knows why the channel has no guide, and is
	// no offer.
	GuideSuggestedSharedID GuideSuggestionReason = "shared_guide_id"
)

// MaxGuideSuggestions bounds the suggestions one channel is offered.
const MaxGuideSuggestions = 25

// GuideSuggestion is a guide channel offered to a lineup channel the
// administrator maps by hand. It is an offer: nothing is matched until the
// administrator picks one.
type GuideSuggestion struct {
	GuideSourceID string
	ChannelKey    string
	DisplayNames  []string
	Reason        GuideSuggestionReason
}

// SuggestionFor is the lineup channel suggestions are for: its name, the
// guide id its playlist entry gives, and the guide source on which matching
// found that id shared with unrelated channels (GuideMatchSharedID), if any.
type SuggestionFor struct {
	Name     string
	GuideID  string
	SharedIn string
}

// GuideNames is one guide source's channels as suggestions read them, each
// guide channel's names parsed once and read with its declarations, as
// matching reads them: a guide channel declared for unrelated channels
// (ambiguous) is offered by no name, and a stray declaration's name counts
// for nothing in resemblance. It is read-only once built and safe to share.
//
// Per guide channel it holds its key and display names (the stored ones,
// which a suggestion answers), each name parsed (its words, numbers and
// core tokens, all sharing one backing array, every token string shared
// with the same token of other names), the name normalized once, and the
// key folded once when it is not lower case already. Bytes estimates it.
type GuideNames struct {
	guideSourceID string
	channels      []namedGuideChannel
	byKey         map[string]int32
	// byFolded holds the keys that are not lower case, folded; a lower case
	// key is found in byKey by the folded id.
	byFolded map[string][]int32
	// byName is each normalized name's guide channel, or -1-k for the k-th
	// list of shared.
	byName map[string]int32
	shared [][]int32
	// Each hash bucket spans candidates[buckets[b]:buckets[b+1]].
	buckets    []int
	candidates []int32
	bytes      int64
}

type namedGuideChannel struct {
	key     string
	names   []string
	offered []parsedName
	stray   []bool
	// ambiguous marks a guide channel declared again and again for unrelated
	// channels (readDeclarations): offered by no name.
	ambiguous bool
}

// NewGuideNames parses a guide source's channels for suggestions.
func NewGuideNames(guideSourceID string, guide []GuideChannel) *GuideNames {
	x := &GuideNames{guideSourceID: guideSourceID, channels: make([]namedGuideChannel, len(guide)),
		byKey: make(map[string]int32, len(guide)), byFolded: map[string][]int32{}, byName: make(map[string]int32, len(guide))}
	tokens := make(map[string]string, len(guide))
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if kept, ok := tokens[s]; ok {
			return kept
		}
		tokens[s] = s
		x.bytes += int64(len(s)) + int64(unsafe.Sizeof(s))
		return s
	}
	var saved int64
	for i, g := range guide {
		d := readDeclarations(g)
		n := namedGuideChannel{key: g.Key, names: g.DisplayNames, ambiguous: d.ambiguous}
		x.bytes += int64(unsafe.Sizeof(n)) + int64(len(g.Key)) + mapEntryBytes
		for _, name := range g.DisplayNames {
			x.bytes += int64(len(name)) + int64(unsafe.Sizeof(name))
		}
		if !d.ambiguous {
			offered, stray := guideOffers(g, d)
			n.offered, n.stray = trimGuideSlice(offered), trimGuideSlice(stray)
			x.bytes += int64(len(n.stray))
			for k := range n.offered {
				saved += x.internName(&n.offered[k], intern)
			}
		}
		x.channels[i] = n
		x.byKey[g.Key] = int32(i)
		if folded := strings.ToLower(g.Key); folded != g.Key {
			x.byFolded[folded] = append(x.byFolded[folded], int32(i))
			x.bytes += int64(len(folded)) + mapEntryBytes
		}
		if d.ambiguous {
			// Matching matches it by no name.
			continue
		}
		for _, name := range g.DisplayNames {
			if d.strays[name] {
				// A stray's name is another channel's: resemblance passes
				// it over, and so does the name.
				continue
			}
			if norm := NormalizeGuideName(name); norm != "" {
				x.addName(norm, int32(i))
			}
		}
	}
	x.indexCandidates(saved)
	return x
}

// Some display names give no tokens, or the key adds an offer. Keep
// only the slots used, even when all the names were dropped.
func trimGuideSlice[T any](s []T) []T {
	if len(s) == cap(s) {
		return s
	}
	out := make([]T, len(s))
	copy(out, s)
	return out
}

// mapEntryBytes is about what one map entry costs beside its key's bytes.
const mapEntryBytes = 48

// addName indexes guide channel i under a normalized name.
func (x *GuideNames) addName(norm string, i int32) {
	at, ok := x.byName[norm]
	switch {
	case !ok:
		x.byName[norm] = i
		x.bytes += int64(len(norm)) + mapEntryBytes
	case at >= 0 && at != i:
		x.shared = append(x.shared, []int32{at, i})
		x.byName[norm] = -int32(len(x.shared)) //nolint:gosec // one list per shared name: fewer than a guide's channels, MaxGuideChannels
		x.bytes += 64
	case at < 0 && x.shared[-at-1][len(x.shared[-at-1])-1] != i:
		// Channels are indexed in order: a channel already listed is the
		// last, so a name thousands share costs one step a channel.
		x.shared[-at-1] = append(x.shared[-at-1], i)
		x.bytes += 4
	}
}

// named answers the guide channels with a normalized name.
func (x *GuideNames) named(norm string) []int32 {
	at, ok := x.byName[norm]
	switch {
	case !ok:
		return nil
	case at >= 0:
		return []int32{at}
	}
	return x.shared[-at-1]
}

// keyed answers the guide channels a guide id names: exactly, else but for
// case.
func (x *GuideNames) keyed(id string) []int32 {
	if i, ok := x.byKey[id]; ok {
		return []int32{i}
	}
	folded := strings.ToLower(id)
	out := slices.Clone(x.byFolded[folded])
	if i, ok := x.byKey[folded]; ok {
		out = append(out, i)
	}
	return out
}

// internName counts the parsed name and returns the bytes saved by
// overlapping its four token lists, including any bare reading.
func (x *GuideNames) internName(p *parsedName, intern func(string) string) int64 {
	all := p.coreTokens[:cap(p.coreTokens)]
	for k, s := range all {
		all[k] = intern(s)
	}
	p.core, p.code = intern(p.core), intern(p.code)
	const tokenBytes = int64(unsafe.Sizeof(""))
	x.bytes += int64(unsafe.Sizeof(*p)) + tokenBytes*int64(len(all))
	saved := tokenBytes * int64(len(p.words)+len(p.numbers)+len(p.raw)+len(p.coreTokens)-len(all))
	if p.bare != nil {
		saved += x.internName(p.bare, intern)
	}
	return saved
}

// Bytes estimates the memory the names hold.
func (x *GuideNames) Bytes() int64 { return x.bytes }

// SuggestGuideChannels offers a lineup channel the guide channels of guides
// that could be its own, at most limit of them, best first: the one its
// guide id names, then those with its very name, then those whose names
// resemble its name, the fewest words apart first; ties by guide source in
// the order given, then by key. The guide channel its guide id names comes
// last, as shared (GuideSuggestedSharedID), when matching would not keep
// the channel on it (refusesID): only on the guide source that refused it.
//
// Resemblance is the matcher's (judge, with the guide channel's
// declarations): what the matcher refuses to keep a channel on for its
// name, such as numbers that disagree ("Gamma 1", "Gamma 2"), a generic
// word and nothing else in common ("Beta News", "Alpha News"), no script in
// common, a stray declaration's name, or any name of a guide channel
// declared for unrelated channels, is not offered. A name two guide
// channels share, which the matcher gives to neither, offers both. Nothing
// is written.
func SuggestGuideChannels(c SuggestionFor, limit int, guides ...*GuideNames) []GuideSuggestion {
	if limit <= 0 {
		return nil
	}
	type ranked struct {
		GuideSuggestion
		tier, distance, guide int
	}
	var found []ranked
	parsed := parseName(c.Name)
	name := NormalizeGuideName(c.Name)
	id := BoundKey(strings.TrimSpace(c.GuideID))
	for gi, guide := range guides {
		offered := map[int32]bool{}
		add := func(i int32, tier, distance int, reason GuideSuggestionReason) {
			if offered[i] {
				return
			}
			offered[i] = true
			g := guide.channels[i]
			found = append(found, ranked{GuideSuggestion: GuideSuggestion{GuideSourceID: guide.guideSourceID, ChannelKey: g.key,
				DisplayNames: g.names, Reason: reason}, tier: tier, distance: distance, guide: gi})
		}
		if id != "" {
			for _, i := range guide.keyed(id) {
				if guide.refusesID(i, parsed, c.SharedIn) {
					add(i, 3, 0, GuideSuggestedSharedID)
				} else {
					add(i, 0, 0, GuideSuggestedByID)
				}
			}
		}
		if name != "" {
			for _, i := range guide.named(name) {
				add(i, 1, 0, GuideSuggestedBySameName)
			}
		}
		if len(offered) == len(guide.channels) {
			continue
		}
		guide.eachCandidate(parsed, func(i int32) {
			if offered[i] {
				return
			}
			g := guide.channels[i]
			if d, ok := closest(parsed, g.offered, g.stray); ok {
				add(i, 2, d, GuideSuggestedBySimilarName)
			}
		})
	}
	slices.SortFunc(found, func(a, b ranked) int {
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(a.distance, b.distance), cmp.Compare(a.guide, b.guide),
			strings.Compare(a.ChannelKey, b.ChannelKey))
	})
	out := make([]GuideSuggestion, 0, min(limit, len(found)))
	for _, r := range found[:min(limit, len(found))] {
		out = append(out, r.GuideSuggestion)
	}
	return out
}

// refusesID reports whether matching would not keep a channel named p on
// the i-th guide channel, which its guide id names: matching left the
// channel shared_id on this guide source (sharedIn), the guide channel is
// declared for unrelated channels, or the channel's name resembles only its
// stray declarations, as a channel alone on the id is judged (keepOnID).
func (x *GuideNames) refusesID(i int32, p parsedName, sharedIn string) bool {
	g := x.channels[i]
	switch {
	case sharedIn != "" && sharedIn == x.guideSourceID, g.ambiguous:
		return true
	case !slices.Contains(g.stray, true):
		return false
	}
	return judge(p, g.offered, g.stray).strayOnly
}

// closest reports whether a name resembles a guide channel's offers as
// judge judges it, and how far it is from the closest offer that it
// resembles: the core tokens (words and numbers, quality tags left out)
// that one of the two has and the other has not. An offer it does not
// resemble, or a stray's, is not measured, nor is one that has next to nothing
// in common with it (shareLittle): matching needs the guide id beside that,
// and here is none.
func closest(p parsedName, offered []parsedName, stray []bool) (int, bool) {
	best := -1
	for k, o := range offered {
		if !judge(p, offered[k:k+1], stray[k:k+1]).resembles {
			continue
		}
		d := 0
		for _, w := range p.coreTokens {
			if !slices.Contains(o.coreTokens, w) {
				d++
			}
		}
		for _, w := range o.coreTokens {
			if !slices.Contains(p.coreTokens, w) {
				d++
			}
		}
		if shareLittle(p, o) {
			continue
		}
		if best < 0 || d < best {
			best = d
		}
	}
	return best, best >= 0
}

// shareLittle reports two names of different words that have no more in
// common than a single letter or one word that says nothing of a channel
// ("up"): no brand ("CW"), and no number. A letter is counted in bytes: one
// character of a script written without spaces is a word. Names with no word
// in common resemble one another by something else, such as initials.
func shareLittle(a, b parsedName) bool {
	word, common := "", 0
	for _, w := range a.words {
		if slices.Contains(b.words, w) {
			word = w
			common++
		}
	}
	if common != 1 || len(a.words) == len(b.words) && len(a.words) == 1 || len(word) > 1 && !shortWords[word] {
		return false
	}
	return !slices.ContainsFunc(a.numbers, func(n string) bool { return slices.Contains(b.numbers, n) })
}

// shortWords are the words of one or two letters that names of any channels
// have in common.
var shortWords = func() map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(`am an as at be by da de di do du el en et go he if il in is it la le me my no on or so
		to un up us we`) {
		out[w] = true
	}
	return out
}()
