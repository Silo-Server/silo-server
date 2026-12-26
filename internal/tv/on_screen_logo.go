package tv

import (
	"fmt"
	"slices"
	"strings"
)

// OnScreenLogo is how a scheduled channel's logo shows over its picture. The
// client draws it from these values and its own position in the program, so
// it costs the server nothing and a file still plays as it is stored. The
// column holds this struct as JSON.
type OnScreenLogo struct {
	// Enabled false keeps the other values for when it is turned on again.
	Enabled bool `json:"enabled"`
	// Corner is one of LogoCorners; a side of the picture, in every language.
	Corner string `json:"corner"`
	// Anchor is what the corner is of: one of LogoAnchors.
	Anchor string `json:"anchor"`
	// Style is one of LogoStyles.
	Style string `json:"style"`
	// WidthPercent and both margins are of the width of what Anchor names, so
	// equal margins are equal distances. MarginXPercent is to the side Corner
	// names, MarginYPercent to its top or bottom.
	WidthPercent   int `json:"width_percent"`
	MarginXPercent int `json:"margin_x_percent"`
	MarginYPercent int `json:"margin_y_percent"`
	OpacityPercent int `json:"opacity_percent"`
	// EverySeconds is how often the logo comes up, counted from the start of
	// the program, and ShowSeconds how long it stays. EverySeconds 0 keeps it
	// up, whatever ShowSeconds is.
	EverySeconds int `json:"every_seconds"`
	ShowSeconds  int `json:"show_seconds"`
	// AvoidCredits keeps it off during the program's intro, recap, credits
	// and preview, where the server knows them.
	AvoidCredits bool `json:"avoid_credits"`
	// ShowOnTune also shows it once, for ShowSeconds, when a viewer comes to
	// the channel.
	ShowOnTune bool `json:"show_on_tune"`
}

var (
	LogoCorners = []string{"top_left", "top_right", "bottom_left", "bottom_right"}
	LogoAnchors = []string{"picture", "screen"}
	LogoStyles  = []string{"color", "white"}
)

// The bounds of an OnScreenLogo. The width keeps a logo a corner mark: no
// setting can cover the picture.
const (
	minLogoWidthPercent   = 4
	maxLogoWidthPercent   = 20
	maxLogoMarginPercent  = 20
	minLogoOpacityPercent = 10
	minLogoShowSeconds    = 5
	minLogoEverySeconds   = 30
	maxLogoSeconds        = 7200
)

func validateOnScreenLogo(logo *OnScreenLogo) error {
	if logo == nil {
		return nil
	}
	refuse := func(member, detail string) error {
		return &FieldError{Field: "on_screen_logo." + member, Detail: detail}
	}
	for _, choice := range []struct {
		member, value string
		allowed       []string
	}{{"corner", logo.Corner, LogoCorners}, {"anchor", logo.Anchor, LogoAnchors}, {"style", logo.Style, LogoStyles}} {
		if !slices.Contains(choice.allowed, choice.value) {
			return refuse(choice.member, "must be one of "+strings.Join(choice.allowed, ", "))
		}
	}
	for _, number := range []struct {
		member          string
		value, min, max int
	}{
		{"width_percent", logo.WidthPercent, minLogoWidthPercent, maxLogoWidthPercent},
		{"margin_x_percent", logo.MarginXPercent, 0, maxLogoMarginPercent},
		{"margin_y_percent", logo.MarginYPercent, 0, maxLogoMarginPercent},
		{"opacity_percent", logo.OpacityPercent, minLogoOpacityPercent, 100},
		{"show_seconds", logo.ShowSeconds, minLogoShowSeconds, maxLogoSeconds},
	} {
		if number.value < number.min || number.value > number.max {
			return refuse(number.member, fmt.Sprintf("must be between %d and %d", number.min, number.max))
		}
	}
	if logo.EverySeconds == 0 {
		return nil
	}
	if logo.EverySeconds < minLogoEverySeconds || logo.EverySeconds > maxLogoSeconds {
		return refuse("every_seconds", fmt.Sprintf("must be 0, or between %d and %d", minLogoEverySeconds, maxLogoSeconds))
	}
	if logo.ShowSeconds >= logo.EverySeconds {
		return refuse("show_seconds", "must be less than every_seconds")
	}
	return nil
}
