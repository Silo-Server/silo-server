package epg

import "strings"

// Guide files end a title with small raised letters, or small capitals, to
// say that a broadcast is live or new. raisedLetters are those they write the
// two words with.
var raisedLetters = map[rune]rune{
	'ᴸ': 'l', 'ˡ': 'l', 'ʟ': 'l',
	'ᴵ': 'i', 'ᶦ': 'i', 'ⁱ': 'i', 'ɪ': 'i',
	'ⱽ': 'v', 'ᵛ': 'v', 'ᴠ': 'v',
	'ᴱ': 'e', 'ᵉ': 'e', 'ᴇ': 'e',
	'ᴺ': 'n', 'ᶰ': 'n', 'ⁿ': 'n', 'ɴ': 'n',
	'ᵂ': 'w', 'ʷ': 'w', 'ᴡ': 'w',
}

// withoutRaisedMarks takes such marks off the end of a title and says which
// they were. A mark is a last word written wholly in raised letters: "Live"
// or "New" in ordinary ones is part of the title, as is any other raised
// word, and so is a mark with no title before it.
func withoutRaisedMarks(title string) (rest string, live, isNew bool) {
	for {
		at := strings.LastIndexByte(title, ' ')
		if at < 0 {
			return title, live, isNew
		}
		word := strings.Map(func(r rune) rune {
			if plain, ok := raisedLetters[r]; ok {
				return plain
			}
			return '?'
		}, title[at+1:])
		switch word {
		case "live":
			live = true
		case "new":
			isNew = true
		default:
			return title, live, isNew
		}
		title = title[:at]
	}
}
