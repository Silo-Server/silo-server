package apiv2

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A channel left unmatched because its guide id is shared by unrelated
// channels says so, with the guide channel the id named; a value this
// build does not know is answered as unmatched.
func TestASharedGuideIDIsAnswered(t *testing.T) {
	m := adminTVGuideMappingOf(livetv.GuideMapping{GuideSourceID: "g1", ChannelKey: "kids.example", Match: livetv.GuideMatchSharedID})
	if m.Match != "shared_guide_id" || m.ChannelKey != "kids.example" || m.GuideSourceID == nil || *m.GuideSourceID != "g1" {
		t.Errorf("mapping = %+v", m)
	}
	if m := adminTVGuideMappingOf(livetv.GuideMapping{GuideSourceID: "g1", ChannelKey: "k", Match: "later"}); m.Match != "none" || m.GuideSourceID != nil {
		t.Errorf("a match value this build does not know = %+v; want unmatched", m)
	}
}
