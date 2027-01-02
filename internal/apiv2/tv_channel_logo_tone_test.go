package apiv2

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// A channel carries its logo's plate when the server judged one, and says
// nothing when it did not, so a client judges it from the pixels.
func TestTVChannelCarriesItsLogosPlate(t *testing.T) {
	judged, err := json.Marshal(tvChannelOf(tv.VisibleChannel{Channel: tv.Channel{ID: "c"}, LogoURL: "https://a/l.webp", LogoTone: "dark"}, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(judged), `"logo_tone":"dark"`) {
		t.Errorf("a judged logo: %s", judged)
	}
	unjudged, _ := json.Marshal(tvChannelOf(tv.VisibleChannel{Channel: tv.Channel{ID: "c"}, LogoURL: "https://a/l.webp"}, time.Time{}))
	if strings.Contains(string(unjudged), "logo_tone") {
		t.Errorf("a logo not judged: %s", unjudged)
	}
}
