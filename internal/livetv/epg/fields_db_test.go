package epg

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// fieldsDoc is a guide of one channel and one program on air at hour with
// everything a guide may say of it, and a rating too long to index.
//
//nolint:misspell // the format names a program's element "programme"
func fieldsDoc(hour time.Time, icon string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="film.example"><display-name>Film</display-name></channel>
  <programme start="` + xmltvTime(hour, "+0000") + `" stop="` + xmltvTime(hour.Add(2*time.Hour), "+0000") + `" channel="film.example">
    <title>A Film</title><desc>A sailor (Ann Actor) returns to a town (Bo Sample).</desc><date>19950601</date><language>en</language><premiere/><previously-shown/>
    <credits><director>Dee Rector</director><actor role="Captain Rowe">Ann Actor</actor></credits>
    <episode-num system="imdb.com">tt0000001</episode-num><star-rating><value>7.5/10</value></star-rating>
    <icon src="` + icon + `"/><image type="still">http://img.example.test/still.jpg</image>
    <image type="poster">http://img.example.test/poster.jpg</image><rating><value>` + randomText(20000) + `</value></rating>
  </programme>
</tv>`
}

// A refresh stores what the guide says of a program beyond its titles, its
// image's address only encrypted, and a second refresh of the same
// document writes nothing, under new settings of the source as well.
func TestARefreshStoresAProgramsOtherFieldsDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	const icon = "http://img.example.test/film.jpg?token=secret-4"
	f.writeDoc("guide.xml", fieldsDoc(hour, icon))
	source := f.guideSource("fields", "guide.xml")
	channel := f.channel("Film", "film.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	var (
		id, language, star, ciphertext, kind string
		year                                 int
		premiere, repeat                     bool
		credits, ids                         []byte
	)
	err := f.pool.QueryRow(context.Background(), `
		SELECT id, COALESCE(release_year, 0), is_premiere, previously_shown, star_rating, language, credits, external_ids, icon_ciphertext, inferred_kind
		FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv' AND title = 'A Film'`, channel).
		Scan(&id, &year, &premiere, &repeat, &star, &language, &credits, &ids, &ciphertext, &kind)
	if err != nil {
		t.Fatal(err)
	}
	var people []map[string]string
	var external map[string]string
	_ = json.Unmarshal(credits, &people)
	_ = json.Unmarshal(ids, &external)
	if year != 1995 || !premiere || !repeat || star != "7.5/10" || language != "en" || len(people) != 2 || people[0]["name"] != "Dee Rector" ||
		people[0]["role"] != "director" || external["imdb.com"] != "tt0000001" || kind != "movie" {
		t.Errorf("stored: year %d premiere %v repeat %v star %q language %q credits %s ids %s kind %q", year, premiere, repeat, star, language, credits, ids, kind)
	}
	if ciphertext == "" || strings.Contains(ciphertext, "img.example.test") {
		t.Fatalf("the image's address is stored as %q; want it encrypted", ciphertext)
	}
	if plain, err := f.publisher.Cipher.Decrypt(ciphertext, secret.RowAAD("tv_epg_programs", "icon_ciphertext", id)); err != nil || plain != icon {
		t.Errorf("decrypted %q, %v", plain, err)
	}
	if people[1]["character"] != "Captain Rowe" {
		t.Errorf("stored credits %s; want the actor's character", credits)
	}
	var date, images string
	var wide, poster bool
	if err := f.pool.QueryRow(context.Background(), `SELECT release_date::text, images_ciphertext, has_wide_image, has_poster FROM tv_epg_programs WHERE id = $1`, id).
		Scan(&date, &images, &wide, &poster); err != nil {
		t.Fatal(err)
	}
	if date != "1995-06-01" || !wide || !poster || images == "" || strings.Contains(images, "img.example.test") {
		t.Errorf("stored: date %q, wide %v, poster %v, images %q; want the full date and both images, encrypted", date, wide, poster, images)
	}
	f.changed = nil
	report, err := f.refresher().RefreshReport(context.Background(), source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.changed) != 0 || report.Published.Channels != 1 {
		t.Errorf("a second refresh of the same document changed %v", f.changed)
	}
	f.resave(source.ID, "guide.xml")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if len(f.changed) != 0 {
		t.Errorf("the same document under new settings changed %v", f.changed)
	}
}

// A publisher without the cipher stores no image, and keeps publishing the
// same document as unchanged, also over images stored with a cipher.
func TestAPublisherWithoutTheCipherStoresNoImageDB(t *testing.T) {
	f := newGuideFixture(t)
	cipher := f.publisher.Cipher
	f.publisher.Cipher = nil
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", fieldsDoc(hour, "http://img.example.test/film.jpg"))
	source := f.guideSource("nocipher", "guide.xml")
	channel := f.channel("Film", "film.example")
	for range 2 {
		f.changed = nil
		if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.changed) != 0 {
		t.Errorf("the second refresh changed %v", f.changed)
	}
	var ciphertext string
	if err := f.pool.QueryRow(context.Background(), `SELECT icon_ciphertext FROM tv_epg_programs WHERE channel_id = $1 AND title = 'A Film'`,
		channel).Scan(&ciphertext); err != nil || ciphertext != "" {
		t.Errorf("icon %q, %v; want none", ciphertext, err)
	}
	f.writeDoc("guide.xml", fieldsDoc(hour, "http://img.example.test/other.jpg"))
	for _, c := range []*secret.Cipher{cipher, nil} {
		f.publisher.Cipher, f.changed = c, nil
		if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.changed) != 0 {
		t.Errorf("a refresh without the cipher changed %v", f.changed)
	}
}

// An image's address sealed under a key the server no longer has reads as
// unknown, not as none: when the guide drops the image the row is cleared,
// so no reader keeps asking for an image nothing can open.
func TestAnAddressSealedUnderAnOldKeyIsClearedDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", fieldsDoc(hour, "http://img.example.test/film.jpg"))
	source := f.guideSource("rotated", "guide.xml")
	channel := f.channel("Film", "film.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	other, err := secret.New([]byte(strings.Repeat("n", 32)))
	if err != nil {
		t.Fatal(err)
	}
	f.publisher.Cipher = other
	f.writeDoc("guide.xml", fieldsDoc(hour, ""))
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	var ciphertext string
	if err := f.pool.QueryRow(context.Background(), `SELECT icon_ciphertext FROM tv_epg_programs WHERE channel_id = $1 AND title = 'A Film'`,
		channel).Scan(&ciphertext); err != nil || ciphertext != "" {
		t.Errorf("icon %q, %v; want it cleared", ciphertext, err)
	}
}

// A guide that gives a program's pictures new addresses, and changes nothing
// else, is no change to a viewer: the row has the newest address of each, and
// the first with the time it left it. Another program in the slot takes none of
// them, one an older server wrote included.
func TestMovedImagesStayKeptUnderTheirFirstAddressDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour).Add(9 * 24 * time.Hour)
	f.writeDoc("guide.xml", fieldsDoc(hour, "http://img.example.test/film.jpg?v=1"))
	source := f.guideSource("moved", "guide.xml")
	channel := f.channel("Film", "film.example")
	refresh := func(doc string) (changed bool) {
		t.Helper()
		f.writeDoc("guide.xml", doc)
		f.changed = nil
		if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
			t.Fatal(err)
		}
		return len(f.changed) != 0
	}
	type kept struct {
		Poster string
		Saved  savedImages
	}
	read := func() (icon string, images kept) {
		t.Helper()
		var id, sealedIcon, sealed string
		if err := f.pool.QueryRow(context.Background(), `SELECT id, icon_ciphertext, images_ciphertext FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv'`,
			channel).Scan(&id, &sealedIcon, &sealed); err != nil {
			t.Fatal(err)
		}
		icon, err := f.publisher.Cipher.Decrypt(sealedIcon, secret.RowAAD(programTable, programIconColumn, id))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := f.publisher.Cipher.Decrypt(sealed, secret.RowAAD(programTable, programImagesColumn, id))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(plain), &images); err != nil {
			t.Fatal(err)
		}
		return icon, images
	}
	doc := func(v, title string) string {
		d := strings.ReplaceAll(fieldsDoc(hour, "http://img.example.test/film.jpg?v="+v), "poster.jpg", "poster.jpg?v="+v)
		return strings.ReplaceAll(d, "A Film", title)
	}
	refresh(doc("1", "A Film"))
	for _, v := range []string{"2", "3"} {
		if refresh(doc(v, "A Film")) {
			t.Errorf("addresses alone moved to v%s, and viewers were told of a change", v)
		}
		icon, images := read()
		if icon != "http://img.example.test/film.jpg?v="+v || images.Saved.Icon != (savedImage{"http://img.example.test/film.jpg?v=1", f.now.Unix()}) ||
			images.Poster != "http://img.example.test/poster.jpg?v="+v || images.Saved.Poster.Address != "http://img.example.test/poster.jpg?v=1" || images.Saved.Still != (savedImage{}) {
			t.Errorf("v%s: icon %q, images %+v; want the newest addresses and the first", v, icon, images)
		}
	}
	if refresh(doc("3", "A Film")) {
		t.Error("the same document again changed something")
	}
	// A server that does not know the images' column writes another program
	// over the row and leaves the column as it was.
	f.exec(`UPDATE tv_epg_programs SET title = 'Another Film', icon_ciphertext = '' WHERE channel_id = $1`, channel)
	refresh(doc("3", "Another Film"))
	if _, images := read(); images.Saved != (savedImages{}) {
		t.Errorf("over an older server's row: %+v; want none of the last program's pictures", images)
	}
	refresh(doc("5", "A Film"))
	refresh(doc("6", "Another Film"))
	if _, images := read(); images.Saved != (savedImages{}) {
		t.Errorf("another program in the slot: %+v; want none of the last one's pictures", images)
	}
	// Many guides title every film of a slot alike: what it says of the film
	// tells them apart.
	refresh(doc("7", "Another Film"))
	refresh(strings.ReplaceAll(doc("8", "Another Film"), "A sailor", "A farmer"))
	if _, images := read(); images.Saved != (savedImages{}) {
		t.Errorf("another film under the same title: %+v; want none of the last one's pictures", images)
	}
}
