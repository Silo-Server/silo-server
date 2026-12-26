package livetv

import (
	"slices"
	"strings"
)

// A guide channel's id often spells the one channel it is for:
// "BetaMovies.us", "ZedTV2-CXYZ.ca". When a guide declares the id for that
// channel and stamps it onto others too, the names it declares disagree, and
// the rules of guide_shared.go trust none of them. A playlist channel whose
// whole name is one the guide declares on the id, and is what the id
// spells, is the id's own channel all the same: it keeps the id whatever the
// others are called, and so do the channels that are plainly the same one.
// Everything else on the id is judged by those rules.

// keepOwn answers which of the channels of one source that reached a guide
// channel by id are the id's own or the same channel as one that is; nil
// when none is.
func keepOwn(names []string, g GuideChannel) []bool {
	labels := idLabels(g.Key)
	if len(labels) == 0 {
		return nil
	}
	declared := map[string]bool{}
	for _, name := range slices.Concat(g.DisplayNames, g.Declared) {
		for _, form := range nameForms(name) {
			declared[form] = true
		}
	}
	var keep []bool
	// own are the id's own names, each reading of them once: the names an id
	// spells read in a handful of ways, however many channels have them.
	type reading struct {
		readingKey
		raw string
	}
	own := map[reading]parsedName{}
	for i, name := range names {
		if slices.ContainsFunc(nameForms(name), func(form string) bool { return declared[form] && slices.Contains(labels, form) }) {
			if keep == nil {
				keep = make([]bool, len(names))
			}
			keep[i] = true
			p := parseName(lastPart(name))
			own[reading{readingKeyOf(p), strings.Join(p.raw, " ")}] = p
		}
	}
	if keep == nil {
		return nil
	}
	for i, name := range names {
		if !keep[i] {
			p := parseName(lastPart(name))
			for _, o := range own {
				if sameAsOwn(p, o) {
					keep[i] = true
					break
				}
			}
		}
	}
	return keep
}

// sameAsOwn reports a name that is the own channel's: it resembles it,
// abbreviates it ("Nat Hist Wild", "National History Wild"), or is its
// feed for a region ("ZBC West" of "ZBC KZBC").
func sameAsOwn(p, own parsedName) bool {
	if _, similar := resemble(p, own); similar {
		return true
	}
	if len(p.numbers) > 0 && len(own.numbers) > 0 && !slices.ContainsFunc(p.numbers, func(n string) bool { return slices.Contains(own.numbers, n) }) {
		return false
	}
	return abbreviates(p.raw, own.raw) || abbreviates(own.raw, p.raw) || regionOf(p, own)
}

// abbreviates reports two names of as many words, two at least, each word
// of short beginning the word of long beside it with three letters or more.
func abbreviates(short, long []string) bool {
	if len(short) < 2 || len(short) != len(long) {
		return false
	}
	for i, w := range short {
		if w != long[i] && (len(w) < 3 || !strings.HasPrefix(long[i], w)) {
			return false
		}
	}
	return true
}

// regionOf reports a name of a distinctive word or more of own's, and
// regional words beside them, one at least.
func regionOf(p, own parsedName) bool {
	regional, shared := false, false
	for _, w := range p.words {
		switch {
		case guideRegionalWords[w]:
			regional = true
		case !slices.Contains(own.words, w):
			return false
		default:
			shared = shared || !guideGenericWords[w]
		}
	}
	return regional && shared
}

// idLabels are what a guide channel's id spells, as NormalizeGuideName
// writes it: the id without its country ("BetaMovies.us"), and without a
// call sign after it ("BetaMovies-CXYZ.ca"). None for an id that is an
// address or a list of parts, or the digest of one too long to keep.
func idLabels(key string) []string {
	label := key
	if i := strings.LastIndexByte(key, '.'); i > 0 && len(key)-i <= 4 && isASCIILetters(key[i+1:]) {
		label = key[:i]
	}
	if strings.ContainsAny(label, ".:/") {
		return nil
	}
	out := []string{NormalizeGuideName(label)}
	if i := strings.LastIndexByte(label, '-'); i > 0 && len(label)-i >= 4 && label[i:] == strings.ToUpper(label[i:]) {
		out = append(out, NormalizeGuideName(label[:i]))
	}
	return slices.DeleteFunc(out, func(l string) bool { return len(l) < 3 })
}

// nameForms are the ways a whole name is written as an id: every letter
// and digit of it, nothing taken for a prefix; without its quality tags;
// each also without a code no list knows before it, and with its "&"
// spelled out. Of a name in parts ("ST | Town | ZBC KZBC"), the last alone.
func nameForms(name string) []string {
	name = lastPart(name)
	var out []string
	add := func(name string) {
		p := readTokens(tokensOf(foldName(name)), false)
		out = append(out, NormalizeGuideName(name), p.core)
	}
	for _, spelled := range []string{name, strings.ReplaceAll(name, "&", " and ")} {
		add(spelled)
		if code, rest, found := strings.Cut(spelled, ":"); found && len(code) >= 2 && len(code) <= 3 && isASCIILetters(code) {
			add(rest)
		}
	}
	slices.Sort(out)
	return slices.DeleteFunc(slices.Compact(out), func(form string) bool { return form == "" })
}

// lastPart is the channel's own name in a name of parts, as a playlist
// writes a place before it ("ST | Town | ZBC KZBC").
func lastPart(name string) string {
	return name[max(strings.LastIndex(name, " | "), strings.LastIndex(name, " / "))+1:]
}
