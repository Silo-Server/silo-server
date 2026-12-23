// Package lang canonicalizes ISO 639 language codes and ISO 3166-1 country
// codes at ingest write sites so equivalent values ("en"/"eng"/"ENG")
// collapse to a single stored form.
package lang

import (
	"strings"

	"golang.org/x/text/language"
)

const (
	legacyEnglishName           = "english"
	canonicalPortugueseBrazil   = "pt-BR"
	canonicalChineseTraditional = "zh-Hant"
)

// CanonicalTag validates a BCP 47 tag, canonicalizing ISO aliases and casing.
// Explicit scripts, regions, variants and extensions are preserved. It accepts
// underscores but no display names. Empty and malformed values return "".
func CanonicalTag(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "_", "-")
	if !languageTagPattern.MatchString(value) {
		return grandfatheredTag(value)
	}
	if hasDuplicateSubtags(value) {
		return ""
	}
	parts := strings.Split(value, "-")
	if len(parts) > 1 && len(parts[1]) == 3 && isAlpha(parts[1]) {
		return canonicalTagCase(value)
	}
	if tag, err := language.Parse(value); err == nil {
		return tag.String()
	}
	// The settings contract is open to well-formed, unregistered subtags.
	return canonicalTagCase(value)
}

// grandfatheredTag resolves the irregular BCP 47 forms the grammar prefilter
// cannot express ("i-klingon", "en-GB-oed", "sgn-BE-FR") to their registered
// replacements. The parser rejects everything else the prefilter rejects, so
// display names and free text still return "".
func grandfatheredTag(value string) string {
	if !strings.Contains(value, "-") {
		return ""
	}
	tag, err := language.Parse(value)
	if err != nil || tag == language.Und {
		return ""
	}
	return tag.String()
}

// hasDuplicateSubtags rejects structurally invalid repeated variants and
// extension singletons while retaining unregistered but well-formed subtags.
func hasDuplicateSubtags(value string) bool {
	parts := strings.Split(strings.ToLower(value), "-")
	variants := make(map[string]struct{})
	singletons := make(map[string]struct{})
	privateUse := parts[0] == "x"
	extensionStarted := false
	for i := 1; i < len(parts); i++ {
		part := parts[i]
		if privateUse {
			continue
		}
		if len(part) == 1 {
			if _, exists := singletons[part]; exists {
				return true
			}
			singletons[part] = struct{}{}
			extensionStarted = true
			if part == "x" {
				privateUse = true
			}
			continue
		}
		if !extensionStarted && (len(part) >= 5 || (len(part) == 4 && part[0] >= '0' && part[0] <= '9')) {
			if _, exists := variants[part]; exists {
				return true
			}
			variants[part] = struct{}{}
		}
	}
	return false
}

// CompatibleTag also recognizes known English display names from legacy
// preferences, subtitle providers and transcription services.
func CompatibleTag(value string) string {
	value = strings.TrimSpace(value)
	if mapped, ok := languageNames[strings.ToLower(value)]; ok {
		value = mapped
	}
	return CanonicalTag(value)
}

// RegisteredTag is CompatibleTag limited to tags whose primary language subtag
// is registered, for reading a language out of free-form names. Words that are
// merely shaped like a language code, such as "cc" or "ai" in a file name,
// return "". The registry includes every ISO 639-3 code, so many three-letter
// words ("sub", "dub") still pass.
func RegisteredTag(value string) string {
	tag := CompatibleTag(value)
	primary, _, _ := strings.Cut(tag, "-")
	if primary == "" {
		return ""
	}
	if _, err := language.ParseBase(primary); err != nil {
		return ""
	}
	return tag
}

// TranslationTag validates and canonicalizes a BCP 47 tag for AI translation
// targets. Unlike CanonicalTag (which preserves private-use subtags, extensions,
// variants, and unregistered subtags for settings and media metadata), it
// accepts only registered, non-private-use language[-script][-region] tags
// (countries and UN M.49 numeric regions such as 001 and 419) and rejects
// undetermined or non-linguistic codes ("und", "mul", "zxx", "mis"). Invalid
// values return "". Every tag it accepts canonicalizes exactly as CanonicalTag
// does, because settings store languages through CanonicalTag and metadata
// localization reads look rows up by that key; a different form here would
// write translations nobody reads.
func TranslationTag(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "_", "-")
	if !translationTagPattern.MatchString(value) {
		return ""
	}
	if !validTranslationSubtags(strings.Split(value, "-")) {
		return ""
	}
	tag, err := language.Parse(value)
	if err != nil || len(tag.Variants()) > 0 || len(tag.Extensions()) > 0 {
		return ""
	}
	base, script, region := tag.Raw()
	if !isTranslatableBase(base) {
		return ""
	}
	if script != (language.Script{}) && !isTranslatableScript(script) {
		return ""
	}
	if region != (language.Region{}) && !isTranslatableRegion(region) {
		return ""
	}
	return tag.String()
}

func validTranslationSubtags(parts []string) bool {
	base, err := language.ParseBase(parts[0])
	if err != nil || !isTranslatableBase(base) {
		return false
	}
	for _, part := range parts[1:] {
		if len(part) == 4 {
			script, err := language.ParseScript(part)
			if err != nil || !isTranslatableScript(script) {
				return false
			}
			continue
		}
		region, err := language.ParseRegion(part)
		if err != nil || !isTranslatableRegion(region) {
			return false
		}
	}
	return true
}

func isTranslatableBase(base language.Base) bool {
	// "und" is the zero language.Base and is rejected here alongside private-use codes.
	if base == (language.Base{}) || base.IsPrivateUse() {
		return false
	}
	switch base.String() {
	case "mul", "zxx", "mis":
		return false
	}
	return true
}

func isTranslatableScript(script language.Script) bool {
	if script == (language.Script{}) || script.IsPrivateUse() {
		return false
	}
	switch script.String() {
	case "Zinh", "Zmth", "Zsye", "Zsym", "Zxxx", "Zyyy", "Zzzz":
		return false
	}
	return true
}

func isTranslatableRegion(region language.Region) bool {
	if region == (language.Region{}) || region.IsPrivateUse() {
		return false
	}
	// Numeric UN M.49 regions are the standard world and macro-region forms
	// (es-419, and OS locales such as ar-001 and en-001). Alphabetic groups
	// (EU, UN, EZ, QO) are not language regions.
	code := region.String()
	if code[0] >= '0' && code[0] <= '9' {
		return region.IsGroup()
	}
	return region.IsCountry() && !region.IsGroup() && code != "UN" && code != "EZ"
}

// bibliographicCodes holds the ISO 639-2/B codes that differ from the 639-2/T
// form. Media filenames and older tags use either spelling.
var bibliographicCodes = map[string]string{
	"sq": "alb", "hy": "arm", "eu": "baq", "my": "bur", "zh": "chi", //nolint:goconst // ISO 639-2/B codes, listed verbatim
	"cs": "cze", "nl": "dut", "fr": "fre", "ka": "geo", "de": "ger", //nolint:goconst // ISO 639-2/B codes, listed verbatim
	"el": "gre", "is": "ice", "mk": "mac", "mi": "mao", "ms": "may",
	"fa": "per", "ro": "rum", "sk": "slo", "bo": "tib", "cy": "wel",
}

// CodeAliases lists the spellings stored values may use for a language: its
// canonical tag plus, for a bare language, the ISO 639-2/T and 639-2/B codes.
// A tag with a script, region or other subtag returns only its canonical form.
// Malformed values return nil.
func CodeAliases(value string) []string {
	canonical := CanonicalTag(value)
	if canonical == "" {
		return nil
	}
	aliases := []string{canonical}
	if strings.Contains(canonical, "-") {
		return aliases
	}
	if tag, err := language.Parse(canonical); err == nil {
		if base, _ := tag.Base(); base.ISO3() != canonical && base.ISO3() != "und" {
			aliases = append(aliases, base.ISO3())
		}
	}
	if code, ok := bibliographicCodes[canonical]; ok {
		aliases = append(aliases, code)
	}
	return aliases
}

// ISO6392 returns the ISO 639-2/T code of value's primary language, the form
// container formats such as MP4 store per track. Undefined, private-use, and
// malformed values return "".
func ISO6392(value string) string {
	primary := PrimaryLanguage(value)
	if primary == "" {
		return ""
	}
	tag, err := language.Parse(primary)
	if err != nil {
		return ""
	}
	base, _ := tag.Base()
	if code := base.ISO3(); code != "und" {
		return code
	}
	return ""
}

// PrimaryLanguage intentionally drops script and region for language matching.
// It never infers a language from an undefined or private-use tag.
func PrimaryLanguage(value string) string {
	canonical := CompatibleTag(value)
	base, _, _ := strings.Cut(canonical, "-")
	if base == "und" || base == "x" {
		return ""
	}
	return base
}

var languageNames = map[string]string{
	legacyEnglishName: "en", "spanish": "es", "french": "fr", "german": "de",
	"italian": "it", "portuguese": "pt", "japanese": "ja", "korean": "ko",
	"chinese": "zh", "russian": "ru", "arabic": "ar", "dutch": "nl",
	"polish": "pl", "swedish": "sv", "norwegian": "no", "danish": "da",
	"finnish": "fi", "greek": "el", "turkish": "tr", "hungarian": "hu",
	"czech": "cs", "romanian": "ro", "hebrew": "he", "hindi": "hi",
	"thai": "th", "vietnamese": "vi", "indonesian": "id", "ukrainian": "uk",
	"bengali": "bn", "bangla": "bn", "bulgarian": "bg", "croatian": "hr",
	"persian": "fa", "farsi": "fa", "malay": "ms", "serbian": "sr",
	"bosnian": "bs", "macedonian": "mk",
	"slovak": "sk", "slovenian": "sl", "tamil": "ta", "telugu": "te",
	"estonian": "et", "latvian": "lv", "lithuanian": "lt", "icelandic": "is",
	"brazilian portuguese": canonicalPortugueseBrazil, "brazillian portuguese": canonicalPortugueseBrazil,
	"portuguese (brazil)": canonicalPortugueseBrazil, "portuguese (portugal)": "pt-PT",
	"european portuguese": "pt-PT", "chinese (traditional)": canonicalChineseTraditional,
	"traditional chinese": canonicalChineseTraditional, "chinese (simplified)": "zh-Hans",
	"simplified chinese": "zh-Hans",
}

// Canonical returns the ISO 639-1 lowercase 2-letter form of value, or the
// 3-letter form for languages without a 2-letter equivalent (e.g. "fil").
// Unparseable inputs are returned trimmed and lowercased verbatim so we
// never silently drop data.
func Canonical(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return ""
	}
	tag, err := language.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	base, conf := tag.Base()
	if conf == language.No || tag == language.Und {
		return trimmed
	}
	return strings.ToLower(base.String())
}

// CanonicalCountry returns the ISO 3166-1 alpha-2 uppercase form. Unparseable
// inputs are returned trimmed and uppercased verbatim.
func CanonicalCountry(value string) string {
	trimmed := strings.ToUpper(strings.TrimSpace(value))
	if trimmed == "" {
		return ""
	}
	region, err := language.ParseRegion(trimmed)
	if err != nil {
		return trimmed
	}
	return region.String()
}

// CanonicalCountries returns a copy of values with each entry canonicalized,
// empties dropped, and repeats removed (first occurrence wins). Providers
// spell the same country differently (TMDB "US", TVDB "usa"), so two codes
// that differ before canonicalization can collapse to one. Preserves nil so
// callers can keep the SQL NULL distinction from an empty array.
func CanonicalCountries(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		c := CanonicalCountry(v)
		if c != "" {
			out = append(out, c)
		}
	}
	return UniqueCountries(out)
}

// UniqueCountries returns values with exact repeats removed, keeping the
// first occurrence's position. It does not canonicalize, so read paths can
// clean rows stored with duplicate codes without rewriting values an admin
// entered by hand. Preserves nil.
func UniqueCountries(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
