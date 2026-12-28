package subtitles

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/language"

	"github.com/Silo-Server/silo-server/internal/lang"
)

// DecodeText returns the text of a subtitle as UTF-8, the encoding every
// subtitle response declares. Files authored before UTF-8 was common are
// often in a legacy code page that only the subtitle's language identifies.
//
// UTF-8 input, and anything that is not a text format, is returned as it is,
// including a UTF-8 BOM; so is UTF-8 with a few damaged bytes, which reads
// better as it is than decoded whole. A UTF-16 file needs its BOM. Bytes containing NUL
// are binary (a VobSub .sub) and stay untouched. Other input is decoded from
// the code page its language uses, chosen between that language's common
// alternatives by the bytes themselves. Without a language, or for a language
// written in Latin script, Windows-1252 applies only when the bytes look like
// Latin text. Without a language, Windows-1255 applies when the bytes can only
// be Hebrew (looksHebrew). Any other input is returned unchanged, since a
// client that detects encodings itself can still read it.
//
// Offline clients keep stored subtitles by DeliveryRevision: a change here
// that alters delivered bytes needs a new revision suffix there.
func DecodeText(format SubtitleFormat, languageTag string, data []byte) []byte {
	if !isTextSubtitleFormat(format) || utf8.Valid(data) {
		return data
	}
	var enc encoding.Encoding
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
		enc = unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM)
	case bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		enc = unicode.UTF16(unicode.BigEndian, unicode.ExpectBOM)
	case damagedUTF8(data), bytes.IndexByte(data, 0) >= 0:
		return data
	default:
		enc = legacyEncoding(languageTag, cueText(format, data))
	}
	if enc == nil {
		return data
	}
	out, err := enc.NewDecoder().Bytes(data)
	// A byte the code page leaves undefined means the guess was wrong.
	if err != nil || bytes.ContainsRune(out, utf8.RuneError) {
		return data
	}
	return out
}

func isTextSubtitleFormat(format SubtitleFormat) bool {
	return SupportsRetime(format) || normalizeFormat(format) == FormatSUB
}

// damagedUTF8 reports whether data, which is not valid UTF-8, is UTF-8 with a
// few invalid bytes: valid multibyte characters outnumber them. Text in a
// legacy code page almost never forms a valid multibyte sequence.
func damagedUTF8(data []byte) bool {
	var multibyte, invalid int
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		switch {
		case r == utf8.RuneError && size == 1:
			invalid++
		case size > 1:
			multibyte++
		}
		data = data[size:]
	}
	return multibyte > invalid
}

// cueText returns the text of data's cues, so the guesses below weigh what is
// read rather than file structure such as ASS headers. Data the cue parser
// cannot read is used whole.
func cueText(format SubtitleFormat, data []byte) []byte {
	// Keep the original empty-line boundaries for encoding detection.
	// Changing the sample can change delivered bytes under the same revision.
	cues, err := parseCuesForFormat(format, data, false)
	if err != nil || len(cues) == 0 {
		return data
	}
	var text bytes.Buffer
	for _, cue := range cues {
		for _, line := range cue.Lines {
			text.WriteString(line)
			text.WriteByte('\n')
		}
	}
	return text.Bytes()
}

// legacyEncoding picks the code page that a subtitle in languageTag, whose
// cues read text, was most likely saved in, or nil when there is no safe
// choice.
func legacyEncoding(languageTag string, text []byte) encoding.Encoding {
	tag, known := knownLanguage(languageTag)
	if !known {
		if enc := latinEncoding(text); enc != nil {
			return enc
		}
		if looksHebrew(text) {
			return charmap.Windows1255
		}
		return nil
	}
	base, _ := tag.Base()
	script, scriptConf := tag.Script()
	switch base.String() {
	case "ru", "be", "bg", "mk":
		return cyrillicEncoding(charmap.KOI8R, text)
	case "uk":
		return cyrillicEncoding(charmap.KOI8U, text)
	case "sr":
		// Serbian subtitles are written in either script; KOI8 has no
		// Serbian letters.
		cyrillic := script.String() == "Cyrl"
		if scriptConf != language.Exact {
			cyrillic = !looksLatin(text)
		}
		if cyrillic {
			return charmap.Windows1251
		}
		return centralEuropeanEncoding(base.String(), text)
	case "pl", "cs", "sk", "sl", "hu", "ro", "hr", "bs":
		return centralEuropeanEncoding(base.String(), text)
	case "el":
		return charmap.Windows1253
	case "tr", "az":
		return charmap.Windows1254
	case "he", "yi":
		return charmap.Windows1255
	case "ar", "fa", "ur":
		return charmap.Windows1256
	case "et", "lv", "lt":
		return charmap.Windows1257
	case "vi":
		return charmap.Windows1258
	case "th":
		return charmap.Windows874
	case "ja":
		return japanese.ShiftJIS
	case "ko":
		return korean.EUCKR
	case "zh":
		// Big5 text decodes as GB18030 without error, so the tag has to
		// name the script or the region.
		if _, regionConf := tag.Region(); scriptConf != language.Exact && regionConf != language.Exact {
			return nil
		}
		if script.String() == "Hant" {
			return traditionalchinese.Big5
		}
		return simplifiedchinese.GB18030
	}
	return latinEncoding(text)
}

// knownLanguage parses languageTag; ok is false when it is empty, unreadable,
// or "und", and so says nothing about the text's script.
func knownLanguage(languageTag string) (tag language.Tag, ok bool) {
	tag, err := language.Parse(lang.CompatibleTag(languageTag))
	return tag, err == nil && !tag.IsRoot()
}

func latinEncoding(data []byte) encoding.Encoding {
	if looksLatin(data) {
		return charmap.Windows1252
	}
	return nil
}

// looksLatin reports whether data reads as Latin-script text: accented
// letters are a small share of the letters. Cyrillic, Greek, Hebrew, and
// Arabic text in a single-byte code page is nearly all high bytes.
func looksLatin(data []byte) bool {
	var ascii, high int
	for _, b := range data {
		switch {
		case b >= 0x80:
			high++
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z':
			ascii++
		}
	}
	return high*4 < ascii
}

// minHebrewFinals is how many different words must end in a final letter
// before text counts as Hebrew. A short text in another code page can match a
// few by chance.
const minHebrewFinals = 10

// looksHebrew reports whether data can only be Hebrew in Windows-1255. Its
// letters, 0xE0 to 0xFA, are also letters in the Cyrillic, Greek, Arabic, and
// Latin code pages, so the range alone proves nothing. The final forms ך, ם,
// ן, ף, and ץ do: they only end a word, while at their bytes other code pages
// have common letters, such as the Cyrillic к and н, that also stand inside
// one. Each different word counts once, so a repeated line adds no evidence.
func looksHebrew(data []byte) bool {
	seen := make(map[string]struct{})
	var finals, foreign int
	for start := 0; start < len(data); {
		end := start
		ascii := true
		for end < len(data) && isWordByte(data[end]) {
			ascii = ascii && data[end] < 0x80
			end++
		}
		word := data[start:end]
		start = end + 1
		if _, ok := seen[string(word)]; ok || ascii || len(word) < 2 {
			continue
		}
		seen[string(word)] = struct{}{}
		last := len(word) - 1
		switch {
		case !isHebrewWord(word):
			foreign++
		case isHebrewFinal(word[last]):
			finals++
		}
	}
	return finals >= minHebrewFinals && finals > 10*foreign
}

// isWordByte reports whether b belongs to a word: an ASCII letter, or any
// byte above ASCII except the punctuation that Windows-1255 subtitles put next
// to words (quotes, dashes, the ellipsis, the no-break space, and the
// direction marks) or inside them (maqaf, geresh, and gershayim).
func isWordByte(b byte) bool {
	switch b {
	case 0x82, 0x84, 0x85, 0x91, 0x92, 0x93, 0x94, 0x96, 0x97, 0xA0, 0xAB, 0xBB, 0xCE, 0xD7, 0xD8, 0xFD, 0xFE:
		return false
	}
	return b >= 0x80 || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// isHebrewWord reports whether word is all Hebrew letters in Windows-1255,
// with a final form nowhere but at its end.
func isHebrewWord(word []byte) bool {
	for i, b := range word {
		if b < 0xE0 || b > 0xFA || isHebrewFinal(b) && i < len(word)-1 {
			return false
		}
	}
	return true
}

// isHebrewFinal reports whether b is ך, ם, ן, ף, or ץ in Windows-1255.
func isHebrewFinal(b byte) bool {
	switch b {
	case 0xEA, 0xED, 0xEF, 0xF3, 0xF5:
		return true
	}
	return false
}

// cyrillicEncoding tells Windows-1251 from KOI8 by the commonest letters,
// о, а, and и, which the two code pages place at different bytes in either
// case. KOI8 is rare in subtitles, so it takes clear evidence.
func cyrillicEncoding(koi8 encoding.Encoding, text []byte) encoding.Encoding {
	var windows, koi int
	for _, b := range text {
		switch b {
		case 0xEE, 0xCE, 0xE0, 0xC0, 0xE8, 0xC8:
			windows++
		case 0xCF, 0xEF, 0xC1, 0xE1, 0xC9, 0xE9:
			koi++
		}
	}
	if koi >= 3 && koi > 2*windows {
		return koi8
	}
	return charmap.Windows1251
}

// serboCroatianLetters are the accented letters of Croatian, Bosnian, and
// Latin-script Serbian.
const serboCroatianLetters = "čćđšžČĆĐŠŽ"

// centralEuropeanLetters are the accented letters of each language that
// Windows-1250 and ISO-8859-2 encode.
var centralEuropeanLetters = map[string]string{
	"pl": "ąćęłńóśźżĄĆĘŁŃÓŚŹŻ",
	"cs": "áčďéěíňóřšťúůýžÁČĎÉĚÍŇÓŘŠŤÚŮÝŽ",
	"sk": "áäčďéíĺľňóôŕšťúýžÁÄČĎÉÍĹĽŇÓÔŔŠŤÚÝŽ",
	"sl": "čšžČŠŽ",
	"hu": "áéíóöőúüűÁÉÍÓÖŐÚÜŰ",
	"ro": "ăâîşţĂÂÎŞŢ",
	"hr": serboCroatianLetters,
	"bs": serboCroatianLetters,
	"sr": serboCroatianLetters,
}

// centralEuropeanEncoding tells Windows-1250 from ISO-8859-2, which place
// several letters at each other's symbols, by which one decodes text into
// more of the language's letters. Windows-1250, the commoner, wins a tie.
func centralEuropeanEncoding(base string, text []byte) encoding.Encoding {
	letters := centralEuropeanLetters[base]
	if countLetters(charmap.ISO8859_2, text, letters) > countLetters(charmap.Windows1250, text, letters) {
		return charmap.ISO8859_2
	}
	return charmap.Windows1250
}

func countLetters(enc encoding.Encoding, text []byte, letters string) int {
	decoded, err := enc.NewDecoder().Bytes(text)
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range string(decoded) {
		if strings.ContainsRune(letters, r) {
			n++
		}
	}
	return n
}
