package apiv2

import "github.com/Silo-Server/silo-server/internal/tv"

// TVOnScreenLogo is how a scheduled channel's logo shows over its picture.
// The client draws it; the server never puts it in a stream. Its members are
// those of tv.OnScreenLogo, in order, so one converts to the other.
type TVOnScreenLogo struct {
	Enabled        bool   `json:"enabled" doc:"Always true in a viewer's channel, which has no on_screen_logo otherwise"`
	Corner         string `json:"corner" enum:"top_left,top_right,bottom_left,bottom_right" doc:"A corner as seen, the same in a right-to-left language"`
	Anchor         string `json:"anchor" enum:"picture,screen" doc:"What the corner is of. picture: the video as the player fits it, inside any bars the player adds. screen: the whole player"`
	Style          string `json:"style" enum:"color,white" doc:"color: the logo as it is. white: every pixel white, its transparency kept"`
	WidthPercent   int    `json:"width_percent" minimum:"4" maximum:"20" doc:"The logo's width, in percent of the width of what anchor names. A client also keeps its height within the same length" example:"9"`
	MarginXPercent int    `json:"margin_x_percent" minimum:"0" maximum:"20" doc:"The space to the left or right edge, whichever corner names, in percent of that same width" example:"4"`
	MarginYPercent int    `json:"margin_y_percent" minimum:"0" maximum:"20" doc:"The space to the top or bottom edge, also in percent of the width: equal numbers are equal distances" example:"4"`
	OpacityPercent int    `json:"opacity_percent" minimum:"10" maximum:"100" example:"60"`
	EverySeconds   int    `json:"every_seconds" minimum:"0" maximum:"7200" doc:"How often the logo comes up, in seconds of the program from its start: by the position of the picture, not the clock. 0 keeps it up; otherwise at least 30" example:"900"`
	ShowSeconds    int    `json:"show_seconds" minimum:"5" maximum:"7200" doc:"How long it stays each time; less than every_seconds. No effect when every_seconds is 0" example:"20"`
	AvoidCredits   bool   `json:"avoid_credits" doc:"Keep the logo off during the file's intro, recap, credits and preview markers. One due then comes up when they end"`
	ShowOnTune     bool   `json:"show_on_tune" doc:"Also show the logo once, for show_seconds, each time the viewer tunes to the channel, as soon as it can be seen. The next program on the same channel is not a new tune. No effect when every_seconds is 0"`
}

func tvOnScreenLogoOf(logo *tv.OnScreenLogo) *TVOnScreenLogo {
	if logo == nil {
		return nil
	}
	return new(TVOnScreenLogo(*logo))
}

// tvShownLogoOf is the on-screen logo a viewer's player draws and its image:
// neither unless it is on and the channel has an image to show.
func tvShownLogoOf(c tv.VisibleChannel) (*TVOnScreenLogo, string) {
	if c.OnScreenLogo == nil || !c.OnScreenLogo.Enabled || c.OnScreenLogoURL == "" || c.SourceID != tv.ScheduledSourceID {
		return nil, ""
	}
	return tvOnScreenLogoOf(c.OnScreenLogo), c.OnScreenLogoURL
}
