package dialogue

import (
	"strings"

	"golang.org/x/text/language"

	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// LanguageKey reduces a subtitle language tag to the language a transcript is
// stored and read under: the language and, when it is not the language's
// usual script, the script. Regions and variants are dropped, so "en-US",
// "en-GB" and "eng" are all "en", and a title that mixes them has one English
// transcript per file. "zh-Hant", "zh-TW" and "zh-HK" are "zh-Hant", apart from
// "zh", "zh-CN" and "zh-Hans". A tag made only of private use ("x-klingon") and
// a tag the registry cannot read stay as they are, so distinct languages never
// merge. A tag that is not a language tag returns the error
// subtitles.NormalizeLanguageCode gives.
func LanguageKey(tag string) (string, error) {
	canonical, err := subtitles.NormalizeLanguageCode(tag)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(canonical, "x-") {
		return canonical, nil
	}
	if parsed, perr := language.Parse(canonical); perr == nil {
		return scriptKey(parsed), nil
	}
	return canonical, nil
}

// scriptKey is the language of tag, then its script when that is not the
// language's usual one. Raw reads the base without inferring one, so "und"
// stays "und".
func scriptKey(tag language.Tag) string {
	base, _, _ := tag.Raw()
	key := base.String()
	script, confidence := tag.Script()
	if key == "und" || confidence == language.No {
		return key
	}
	if usual, _ := language.Make(key).Script(); usual == script {
		return key
	}
	return key + "-" + script.String()
}
