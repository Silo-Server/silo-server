package livetv

import (
	"slices"
	"testing"
)

// TestTheIDsOwnChannelKeepsIt pins which channels keep a guide id the guide
// stamps onto several: the one the id spells and its copies, whatever the
// others are, and never one for being declared on the id alone. Each row
// was a real refusal, under another name.
func TestTheIDsOwnChannelKeepsIt(t *testing.T) {
	for _, c := range []struct {
		name, key string
		declared  []string
		channels  []string
		keep      []string
	}{
		{"a name that begins like a country", "CANNetwork.us", []string{"4K: CAN Network", "QXW: CAN Network", "CAN Network"},
			[]string{"CAN Network", "4K: CAN Network", "QXW: CAN Network"}, []string{"CAN Network", "4K: CAN Network", "QXW: CAN Network"}},
		{"another name declared beside it", "QXMovies.us", []string{"QX Movies", "QXW: QXM"}, []string{"QX Movies", "QXW: QXM"}, []string{"QX Movies"}},
		{"an abbreviation of it", "NationalHistoryWild.uk", []string{"Nat His Wild", "National History Wild"},
			[]string{"National History Wild", "Nat His Wild", "Nat His Wild HD"}, []string{"National History Wild", "Nat His Wild", "Nat His Wild HD"}},
		{"a station after its place, and its feed for a region", "ZBCKZBC.us", []string{"ZBC West", "ST | Town | ZBC KZBC"},
			[]string{"ST | Town | ZBC KZBC", "ZBC West"}, []string{"ST | Town | ZBC KZBC", "ZBC West"}},
		{"a call sign after the id", "CXV2Barrow-CXYZ.ca", []string{"CXV 2 Barrow", "CXV 2 Tornado"}, []string{"CXV 2 Tornado", "CXV 2 Barrow"}, []string{"CXV 2 Barrow"}},
		{"the number of its name", "NQL 14", []string{"NQL 14:", "NQL 15:"}, []string{"NQL 14:", "NQL 15:"}, []string{"NQL 14:"}},
		{"another channel of its brand", "QuillEurope.uk", []string{"Quill Europe", "Quill News"}, []string{"Quill News"}, nil},
		{"an unrelated channel on another's id", "Q&E.mx", []string{"MX: Q&E", "USL: ANDES TV"}, []string{"USL: ANDES TV"}, nil},
		{"events under an id of parts", "Events.NQA.11", []string{"NQA 11: NO EVENT", "NQA 12: NO EVENT"}, []string{"NQA 11: NO EVENT", "NQA 12: NO EVENT"}, nil},
		{"shows under an id that names neither", "C12.298.list.example", []string{"Going Nowhere", "Ten Pieces"}, []string{"Going Nowhere", "Ten Pieces"}, nil},
		{"what the id spells, undeclared there", "QuillGold.uk", []string{"Star Gold"}, []string{"Quill Gold", "Moss Radio"}, nil},
	} {
		channels := make([]MappableChannel, len(c.channels))
		for i, name := range c.channels {
			channels[i] = MappableChannel{ID: name, SourceID: "s1", GuideID: c.key, Name: name}
		}
		got := MatchGuide("g1", channels, []GuideChannel{{Key: c.key, DisplayNames: c.declared, Declarations: len(c.declared), Declared: c.declared}})
		var kept []string
		for _, name := range c.channels {
			if got[name].Match == GuideMatchID {
				kept = append(kept, name)
			}
		}
		if c.keep != nil && !slices.Equal(kept, c.keep) || c.keep == nil && len(kept) == len(c.channels) {
			t.Errorf("%s: %q kept; want %q", c.name, kept, c.keep)
		}
	}
}
