package subtitles

import (
	"bytes"
	"testing"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestDeliveryBytesUnsupportedFormatServesStoredBytes(t *testing.T) {
	data := []byte("{1}{2}microdvd")
	got, err := DeliveryBytes(&DownloadedSubtitle{ID: 8, Format: FormatSUB, Timing: Timing{OffsetMS: 100}}, data)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("unsupported format: %q %v", got, err)
	}
}

func TestDeliveryBytesPreservesLegacySRTEncoding(t *testing.T) {
	// The positioning fields put this sample over the Windows-1252 threshold
	// only when the encoding probe keeps its original empty-line boundaries.
	data := []byte("1\n00:00:01,000 --> 00:00:02,000\nCaf\xe9\n \n" +
		"2\n00:00:03,000 --> 00:00:04,000 X1:1 X2:2 Y1:1 Y2:2\na\n")
	got, err := DeliveryBytes(&DownloadedSubtitle{Format: FormatSRT, Language: "fr"}, data)
	want := bytes.Replace(data, []byte{0xe9}, []byte("é"), 1)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("delivered subtitle: %q %v", got, err)
	}
}

// Without a language only text that can be nothing but Hebrew is decoded as
// Windows-1255. Its letter bytes are letters in other code pages too.
func TestExternalDeliveryUntaggedLegacyText(t *testing.T) {
	const hebrew = "שלום לכולם, אתם הולכים הביתה?\nכן, אנחנו עייפים מאוד היום.\n" +
		"האנשים בבית הישן לא יודעים כלום.\nאין זמן, הילדים ישנים ואני הולך לישון.\n"
	// Many of these words end in a byte that is a Hebrew final form, and none
	// has a letter whose byte Windows-1255 leaves undefined (ы, ь, or я).
	const russian = "он сразу дал брату сок. в саду, в лесу и в домах так мало света.\n" +
		"всех моих гостей жду там, тех и этих.\nэто сон, но он помнил их голоса.\n" +
		"потом брат долго шёл один к морю, а вечером пил чай.\n"
	tests := []struct {
		name     string
		language string
		enc      encoding.Encoding
		text     string
		decoded  bool
	}{
		{"hebrew", "", charmap.Windows1255, hebrew, true},
		{"hebrew tagged undetermined", "und", charmap.Windows1255, hebrew, true},
		{"hebrew tagged otherwise", "en", charmap.Windows1255, hebrew, false},
		{"hebrew too short to tell", "", charmap.Windows1255, "שלום, מה שלומך היום?\n", false},
		{"latin", "", charmap.Windows1252, "Où est passé le café ?\nTrès bien, à bientôt.\n", true},
		{"cyrillic windows", "", charmap.Windows1251, russian, false},
		{"cyrillic koi8", "", charmap.KOI8R, russian, false},
		{"cyrillic dos", "", charmap.CodePage866, russian, false},
		{"greek", "", charmap.Windows1253, "το σπιτι μας ειναι κοντα στον σταθμο και στην πολη.\n" +
			"δεν ξερω που πηγαν ολοι αυτοι οι ανθρωποι.\nτον ειδα στον κηπο με την αδελφη του.\n", false},
		{"arabic", "", charmap.Windows1256, "مرحبا يا صديقي، كيف حالك اليوم؟\nنحن ذاهبون إلى البيت مع الأولاد.\n" +
			"هل تعرف من أين جاء هذا الرجل؟\n", false},
		{"chinese", "", simplifiedchinese.GB18030, "今天我们去海边吧。\n她已经回家了。\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := "1\n00:00:01,000 --> 00:00:09,000\n" + tt.text
			stored, err := tt.enc.NewEncoder().Bytes([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			want := stored
			if tt.decoded {
				want = []byte(text)
			}
			got, err := ExternalDeliveryBytes(t.Context(), nil, 1, FormatSRT, tt.language, stored)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("delivered %q, %v; want %q", got, err, want)
			}
		})
	}
}
