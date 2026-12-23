package aitranslate

import (
	"strings"

	"golang.org/x/text/language"

	serverlang "github.com/Silo-Server/silo-server/internal/lang"
)

// languageNames maps common ISO 639-1 codes to English names. The model handles
// bare codes acceptably, but full names noticeably improve translation quality,
// so we resolve the common cases and fall back to the raw code otherwise.
var languageNames = map[string]string{
	"ar": "Arabic", "bg": "Bulgarian", "bn": "Bengali", "cs": "Czech",
	"da": "Danish", "de": "German", "el": "Greek", "en": "English",
	"es": "Spanish", "et": "Estonian", "fa": "Persian", "fi": "Finnish",
	"fr": "French", "he": "Hebrew", "hi": "Hindi", "hr": "Croatian",
	"hu": "Hungarian", "id": "Indonesian", "it": "Italian", "ja": "Japanese",
	"ko": "Korean", "lt": "Lithuanian", "lv": "Latvian", "ms": "Malay",
	"nl": "Dutch", "no": "Norwegian", "pl": "Polish", "pt": "Portuguese",
	"ro": "Romanian", "ru": "Russian", "sk": "Slovak", "sl": "Slovenian",
	"sr": "Serbian", "sv": "Swedish", "ta": "Tamil", "th": "Thai",
	"tr": "Turkish", "uk": "Ukrainian", "vi": "Vietnamese", "zh": "Chinese",
	"pt-br": "Brazilian Portuguese", "pt-pt": "European Portuguese",
	"zh-hant": "Traditional Chinese", "zh-hans": "Simplified Chinese",
	"es-419":  "Latin American Spanish",
	"sr-latn": "Serbian (Latin)", "sr-cyrl": "Serbian (Cyrillic)",
}

// CanonicalTargetTag validates value as a translation target language and folds
// variants that produce the same prompt onto one job key. The variants handled
// here (pt-BR, pt-PT, zh-Hans, zh-Hant, es-419, sr-Latn, sr-Cyrl) keep their own
// key. Other variants fold onto the primary language only when languageNames
// names it, since LanguageDisplayName then prompts with that name alone. Any
// other language reaches the model as the full tag, whose script or region
// decides what it writes (az-Cyrl, pa-Arab), so the tag is kept, minus a script
// the language is always written in (hy-Armn is hy). Returns "" for invalid or
// non-linguistic tags.
func CanonicalTargetTag(value string) string {
	tag := serverlang.TranslationTag(value)
	if tag == "" {
		return ""
	}
	if parsed, err := language.Parse(tag); err == nil {
		if folded, err := language.SuppressScript.Canonicalize(parsed); err == nil {
			tag = folded.String()
		}
	}
	lower := strings.ToLower(tag)
	primary, rest, hasSubtag := strings.Cut(lower, "-")
	if !hasSubtag {
		return tag
	}
	switch primary {
	case "zh":
		switch {
		case strings.HasPrefix(rest, "hans") || rest == "cn" || rest == "sg":
			return "zh-Hans"
		case strings.HasPrefix(rest, "hant") || rest == "tw" || rest == "hk" || rest == "mo":
			return "zh-Hant"
		}
	case "pt":
		if rest == "br" {
			return "pt-BR"
		}
		if rest == "pt" {
			return "pt-PT"
		}
	case "es":
		if rest == "419" {
			return "es-419"
		}
	case "sr":
		if strings.HasPrefix(rest, "latn") {
			return "sr-Latn"
		}
		if strings.HasPrefix(rest, "cyrl") {
			return "sr-Cyrl"
		}
	}
	if _, named := languageNames[primary]; named {
		return primary
	}
	return tag
}

// LanguageCodeFromName maps an English language name back to its ISO 639-1
// code — Whisper endpoints report detected languages as names ("english")
// while local servers report codes. Returns "" when unknown.
func LanguageCodeFromName(name string) string {
	if canonical := serverlang.CompatibleTag(name); canonical != "" {
		return canonical
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}
	for code, display := range languageNames {
		if strings.ToLower(display) == name {
			return code
		}
	}
	return ""
}

// LanguageDisplayName returns a human-readable language name for a code, or
// the trimmed code itself when unknown. An empty code yields an empty string.
func LanguageDisplayName(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	if canonical := serverlang.CanonicalTag(code); canonical != "" {
		code = canonical
	}
	base := strings.ToLower(strings.ReplaceAll(code, "_", "-"))
	if name, ok := languageNames[base]; ok {
		return name
	}
	if i := strings.IndexAny(base, "-_"); i >= 0 {
		base = base[:i]
	}
	if name, ok := languageNames[base]; ok {
		return name
	}
	return code
}
