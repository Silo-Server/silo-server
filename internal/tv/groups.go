package tv

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/Silo-Server/silo-server/internal/access"
)

// Groups of live channels, as viewers browse them.
//
// A live source puts most of its channels in a group (tv_channels.
// source_group, written by each refresh). A viewer is shown those groups as
// a facet of its own lineup, not as collections: a group is not access, it
// is computed from the channels the profile lists, so a channel the rules
// withhold from the profile is in no group name and no count it is shown.
// The same name from two sources is one group: the viewer is never shown
// which source a channel came from, and two "News" entries it could not
// tell apart would only be noise. A channel with no group is in none, and
// the empty name is never a group.

// MaxGroupRunes bounds a group's name as a viewer is shown it. A refresh
// stores at most as much (the playlist reader's bound).
const MaxGroupRunes = 200

// VisibleGroup is one group of the channels a profile lists.
type VisibleGroup struct {
	// Name is the group as ViewerGroup shows it; never empty.
	Name string
	// Channels is how many of the profile's listed channels are in it, at
	// least one: what the channel list keeps for this group.
	Channels int
}

// ViewerGroup is a source's group text as a viewer is shown it, and the one
// form a group is matched by. It is a fixed point: a name it gives reads
// again as itself, so a name the group list answers matches as it is.
//
// A source's text is untrusted:
//   - Spaces (tabs and line breaks too) separate words: each run becomes one
//     space and the ends are trimmed.
//   - Invalid UTF-8, other control characters and invisible format
//     characters (Unicode category Cf: the byte order mark, zero-width
//     space, word joiner, soft hyphen, and the marks that override text
//     direction) are dropped, leaving nothing in their place.
//   - The two joiners, U+200C and U+200D, are format characters some
//     scripts and emoji need (a Persian word, a Devanagari conjunct, a
//     family emoji). Each is kept only between two visible characters and
//     dropped anywhere else. The tag characters U+E0020 to U+E007F are kept
//     after the black flag that begins a subdivision flag, and dropped
//     anywhere else.
//   - The result is in NFC, so text composed two ways is one name.
//   - It is cut to MaxGroupRunes, never between a character and the marks,
//     joiners, modifiers or tags that belong to it, nor inside a flag.
//
// Empty means no group.
func ViewerGroup(raw string) string {
	if plainGroup(raw) {
		return raw
	}
	runes := []rune(strings.ToValidUTF8(raw, ""))
	kept := make([]rune, 0, len(runes))
	for i, r := range runes {
		switch {
		case unicode.IsSpace(r):
			kept = append(kept, ' ')
		case r == zeroWidthJoiner || r == zeroWidthNonJoiner:
			if len(kept) > 0 && visibleRune(kept[len(kept)-1]) && i+1 < len(runes) && visibleRune(runes[i+1]) {
				kept = append(kept, r)
			}
		case isTagRune(r):
			if len(kept) > 0 && (kept[len(kept)-1] == blackFlag || isTagRune(kept[len(kept)-1])) {
				kept = append(kept, r)
			}
		case visibleRune(r):
			kept = append(kept, r)
		}
	}
	name := norm.NFC.String(strings.Join(strings.Fields(string(kept)), " "))
	if utf8.RuneCountInString(name) > MaxGroupRunes {
		name = strings.TrimRight(cutWhole(name, MaxGroupRunes), " ")
	}
	return name
}

const (
	zeroWidthNonJoiner = '\u200c'
	zeroWidthJoiner    = '\u200d'
	blackFlag          = '\U0001F3F4'
)

// visibleRune reports a character that shows: not a space, a control
// character, a format character or the replacement for invalid text.
func visibleRune(r rune) bool {
	return r != utf8.RuneError && !unicode.IsSpace(r) && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r)
}

func isTagRune(r rune) bool { return r >= '\U000E0020' && r <= '\U000E007F' }

// cutWhole cuts s to at most limit runes, moving the cut back so that it
// falls between two characters a reader sees as two: not before a mark, a
// joiner, a skin tone, a tag or the second half of a flag, nor after a
// joiner.
func cutWhole(s string, limit int) string {
	runes := []rune(s)
	cut := limit
	for cut > 0 && cut < len(runes) && (belongsToPrevious(runes[cut]) || runes[cut-1] == zeroWidthJoiner ||
		runes[cut-1] == zeroWidthNonJoiner || splitsFlag(runes, cut)) {
		cut--
	}
	return string(runes[:cut])
}

// belongsToPrevious reports a character drawn as part of the one before it.
func belongsToPrevious(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) || r == zeroWidthJoiner || r == zeroWidthNonJoiner ||
		isTagRune(r) || (r >= '\U0001F3FB' && r <= '\U0001F3FF')
}

// splitsFlag reports a cut between the two regional indicators of a flag:
// after an odd run of them.
func splitsFlag(runes []rune, cut int) bool {
	n := 0
	for i := cut - 1; i >= 0 && isRegionalIndicator(runes[i]); i-- {
		n++
	}
	return n%2 == 1 && isRegionalIndicator(runes[cut])
}

func isRegionalIndicator(r rune) bool { return r >= '\U0001F1E6' && r <= '\U0001F1FF' }

// plainGroup reports text ViewerGroup leaves as it is: printable ASCII with
// no space at either end and none doubled. Nearly every group is such text,
// and the lineup reads one for each of its channels.
func plainGroup(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > MaxGroupRunes || s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e || (c == ' ' && s[i-1] == ' ') {
			return false
		}
	}
	return true
}

// lineupGroups is a profile's groups, worked out once, on first use, from
// its base's group index (baseGroups) and what the profile lists: most
// reads of a lineup never ask for them. It is shared by every copy of the
// lineup, the cached one's included.
type lineupGroups struct {
	once   sync.Once
	groups []VisibleGroup
	// bytes is what groups and shown hold, counted in the view's cost once
	// worked out.
	bytes atomic.Int64

	shownOnce sync.Once
	shown     []VisibleGroup
}

// visibleGroups returns the groups of the profile's listed channels, by name
// without regard to case, then as written. The slice is shared: read it. A
// profile that lists every channel reads the base's list; any other works
// out its own once, which its view then counts.
func (l lineup) visibleGroups() []VisibleGroup {
	if l.groups == nil || l.base == nil {
		return nil
	}
	index := l.base.groupIndex()
	if l.listsEvery() {
		return index.all
	}
	built := false
	l.groups.once.Do(func() {
		groups := make([]VisibleGroup, 0, len(index.members))
		for name, places := range index.members {
			n := 0
			for _, place := range places {
				if l.lists(place) {
					n++
				}
			}
			if n > 0 {
				groups = append(groups, VisibleGroup{Name: name, Channels: n})
			}
		}
		sortGroups(groups)
		l.groups.groups = slices.Clone(groups) // its own size: groups has room for every group
		l.groups.bytes.Add(int64(visibleGroupBytes * len(groups)))
		built = true
	})
	if built {
		l.base.grown()
	}
	return l.groups.groups
}

// shownGroups are visibleGroups without those a collection the profile is
// shown already is: one that keeps the group in sync and holds every channel
// the profile lists under its name. With a channel left out, or a group of
// the same name from another source, the group says something the collection
// does not, and stays.
func (l lineup) shownGroups() []VisibleGroup {
	groups := l.visibleGroups()
	if !slices.ContainsFunc(l.collections, func(c VisibleCollection) bool { return c.Follows() }) {
		return groups
	}
	built := false
	l.groups.shownOnce.Do(func() {
		index := l.base.groupIndex()
		repeated := map[string]struct{}{}
		for _, collection := range l.collections {
			if !collection.Follows() {
				continue
			}
			held := bitsOf(l.base.members[collection.ID], len(l.base.channels))
			for _, group := range collection.Groups {
				name := ViewerGroup(group.Group)
				if !slices.ContainsFunc(index.members[name], func(place int32) bool { return l.lists(place) && !hasBit(held, place) }) {
					repeated[name] = struct{}{}
				}
			}
		}
		l.groups.shown = make([]VisibleGroup, 0, len(groups))
		for _, group := range groups {
			if _, ok := repeated[group.Name]; !ok {
				l.groups.shown = append(l.groups.shown, group)
			}
		}
		l.groups.bytes.Add(int64(visibleGroupBytes * len(groups)))
		built = true
	})
	if built {
		l.base.grown()
	}
	return l.groups.shown
}

// sortGroups puts groups in the order a profile reads them: by name without
// regard to case, then as written.
func sortGroups(groups []VisibleGroup) {
	slices.SortFunc(groups, func(a, b VisibleGroup) int {
		return cmp.Or(compareFolded(a.Name, b.Name), strings.Compare(a.Name, b.Name))
	})
}

// pageOf returns items from the offset-th on, at most limit of them; a
// negative offset or limit counts as 0. It is a slice of items, not a copy.
func pageOf[T any](items []T, offset, limit int) []T {
	rest := items[min(max(offset, 0), len(items)):]
	return rest[:min(max(limit, 0), len(rest))]
}

// VisibleChannelPage is VisibleChannels for one page: the page of the
// channels query lists that at opens, at most limit; where in the list it
// starts; how many the list holds; and the lineup revision. Only the page
// is copied (see listedWindow).
func (p *Projector) VisibleChannelPage(ctx context.Context, scope access.Scope, query ChannelQuery, at ListPosition, limit int) (
	channels []VisibleChannel, offset, total int, revision PageRevision, err error,
) {
	l, err := p.queryLineup(ctx, scope, query)
	if err != nil {
		return nil, 0, 0, PageRevision{}, err
	}
	if l, err = p.withNow(ctx, l, query, p.now()); err != nil {
		return nil, 0, 0, PageRevision{}, err
	}
	channels, offset, total, err = l.listedPage(query, at, limit, &revision.Search)
	if err != nil {
		return nil, 0, 0, PageRevision{}, err
	}
	revision.Lineup = l.revision
	return channels, offset, total, revision, nil
}

// compareFolded compares two names as their lower case.
func compareFolded(a, b string) int {
	for a != "" && b != "" {
		ra, na := utf8.DecodeRuneInString(a)
		rb, nb := utf8.DecodeRuneInString(b)
		if c := cmp.Compare(unicode.ToLower(ra), unicode.ToLower(rb)); c != 0 {
			return c
		}
		a, b = a[na:], b[nb:]
	}
	return cmp.Compare(len(a), len(b))
}

// VisibleGroups returns the groups of the channels the profile lists, by
// name, without those a collection it is shown already is (shownGroups), and
// the profile's lineup revision. The slice may be the cached
// lineup's own: the caller reads it.
func (p *Projector) VisibleGroups(ctx context.Context, scope access.Scope) (groups []VisibleGroup, lineupRevision string, err error) {
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return nil, "", err
	}
	return l.shownGroups(), l.revision, nil
}

// ListsGroup says whether the profile lists a channel of the group, whether
// or not VisibleGroups names it: what already plays a group goes on doing so
// when a collection comes to stand for it.
func (p *Projector) ListsGroup(ctx context.Context, scope access.Scope, group string) (bool, error) {
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return false, err
	}
	name := ViewerGroup(group)
	return slices.ContainsFunc(l.visibleGroups(), func(g VisibleGroup) bool { return g.Name == name }), nil
}
