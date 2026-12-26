package tv

import (
	"errors"
	"testing"
)

// TestAnOnScreenLogoStaysACornerMark pins the bounds that keep a stored logo
// from covering the picture or naming something no client can draw, and the
// member each refusal names.
func TestAnOnScreenLogoStaysACornerMark(t *testing.T) {
	good := OnScreenLogo{
		Enabled: true, Corner: "bottom_right", Anchor: "picture", Style: "color",
		WidthPercent: 9, MarginXPercent: 4, MarginYPercent: 20, OpacityPercent: 60, EverySeconds: 900, ShowSeconds: 20,
	}
	validate := func(edit func(*OnScreenLogo)) error {
		logo := good
		edit(&logo)
		return ValidateChannel(Channel{Name: "Movies", OnScreenLogo: &logo})
	}
	for name, edit := range map[string]func(*OnScreenLogo){
		"as it is":                   func(*OnScreenLogo) {},
		"always on ignores how long": func(l *OnScreenLogo) { l.EverySeconds, l.ShowSeconds = 0, 3600 },
	} {
		if err := validate(edit); err != nil {
			t.Errorf("%s: %v, want it accepted", name, err)
		}
	}
	for member, edit := range map[string]func(*OnScreenLogo){
		"corner":           func(l *OnScreenLogo) { l.Corner = "center" },
		"anchor":           func(l *OnScreenLogo) { l.Anchor = "" },
		"style":            func(l *OnScreenLogo) { l.Style = "url(x)" },
		"width_percent":    func(l *OnScreenLogo) { l.WidthPercent = 100 },
		"margin_x_percent": func(l *OnScreenLogo) { l.MarginXPercent = -1 },
		"margin_y_percent": func(l *OnScreenLogo) { l.MarginYPercent = 21 },
		"opacity_percent":  func(l *OnScreenLogo) { l.OpacityPercent = 0 },
		"every_seconds":    func(l *OnScreenLogo) { l.EverySeconds = 10 },
		"show_seconds":     func(l *OnScreenLogo) { l.ShowSeconds = l.EverySeconds },
	} {
		var field *FieldError
		if err := validate(edit); !errors.As(err, &field) || field.Field != "on_screen_logo."+member {
			t.Errorf("%s: %v, want it refused at that member", member, err)
		}
	}
}
