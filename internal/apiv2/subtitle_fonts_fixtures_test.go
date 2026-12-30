package apiv2

import "net/http"

// subtitleFontFixtureCases pin the document a client reads before it asks for a
// subtitle font.
func subtitleFontFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "get_subtitle_fonts_capability_not_configured", operationID: "getSubtitleFontsCapability",
			scenario: "A server without the CJK subtitle font installed.",
			method:   http.MethodGet, path: "/api/v2/capabilities/subtitle-fonts", headers: with(bearer(memberToken), "X-Profile-Id", "p-owner"),
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"}, schema: "#/components/schemas/SubtitleFontsCapability"},
	}
}
