package tv

import (
	"cmp"
	"strings"
)

// channelKey is what compareKeys reads of a channel, read once.
type channelKey struct {
	major, minor  int
	numbered      bool
	number, lower string
	name, id      string
	index         int
}

func keyOf(c Channel, index int) channelKey {
	major, minor, ok := channelNumber(c.Number)
	return channelKey{major: major, minor: minor, numbered: ok, number: c.Number, lower: strings.ToLower(c.Name), name: c.Name, id: c.ID, index: index}
}

// compareKeys is lineup order: channels whose number reads as a number
// ("5", "5.1", "5-2") by that number, then the others by their number as
// text, then by name and id. Number is a display string, so the order is a
// presentation default and nothing may key on it.
func compareKeys(a, b channelKey) int {
	if a.numbered != b.numbered {
		if a.numbered {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(a.major, b.major), cmp.Compare(a.minor, b.minor), cmp.Compare(a.number, b.number),
		cmp.Compare(a.lower, b.lower), cmp.Compare(a.name, b.name), cmp.Compare(a.id, b.id))
}
