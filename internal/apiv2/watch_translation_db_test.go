package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// translatedBullet is a bullet of a recap section with the line it cites.
type translatedBullet struct {
	Text string `json:"text"`
	Line *struct {
		Text         string  `json:"text"`
		StartSeconds float64 `json:"start_seconds"`
	} `json:"line"`
}

// translatedSection is a recap section with the member a translation adds.
type translatedSection struct {
	State       string `json:"state"`
	Language    string `json:"language"`
	Translation *struct {
		State    string `json:"state"`
		Language string `json:"language"`
	} `json:"translation"`
	Bullets []translatedBullet `json:"bullets"`
}

type translatedCompanion struct {
	Previously translatedSection `json:"previously"`
}

// translationWorld is a series of three episodes whose "Previously on" for the
// third is written, in English, by the owner.
func translationWorld(t *testing.T, options ...recapOption) (*recapWorld, recapSeries) {
	t.Helper()
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t), options...)
	w.ready(s, 0, 0)
	w.ready(s, 1, 0)
	w.warm(s, 2)
	return w, s
}

// portugueseWorld is a series of three episodes whose "Previously on" for the
// third is written, in Portuguese, by the owner: the playing file has only a
// Portuguese track and the earlier files no text, so the recap reads their
// synopses.
func portugueseWorld(t *testing.T, options ...recapOption) (*recapWorld, recapSeries) {
	t.Helper()
	pool := viewerAccessTestPool(t)
	silent := []recapFile{{resolution: "1080p", noText: true}}
	s := seedRecapSeries(t, pool, "PG", 10, silent, silent, []recapFile{{resolution: "1080p", language: "por"}})
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t), options...)
	w.warm(s, 2)
	return w, s
}

// withAppLanguage gives the world a user store whose owner profile has app
// language language set, so the handler finds it in the profile.
func withAppLanguage(t *testing.T, language string) recapOption {
	t.Helper()
	db, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.DB.SetMaxOpenConns(1)
	store := userdb.NewSQLiteUserStore(db.DB)
	ctx := context.Background()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: dialogueOwner, Name: "Owner"}); err != nil {
		t.Fatal(err)
	}
	id := userstore.SettingIdentity{Key: settingskeys.UiAppLanguage, Scope: settingscontract.ScopeProfile, ProfileID: dialogueOwner}
	if _, err := store.UpsertSettingValue(ctx, id, json.RawMessage(strconv.Quote(language))); err != nil {
		t.Fatal(err)
	}
	return func(w *recapWorld) { w.stores = singleStoreProvider{store: store} }
}

// postIn asks for the "Previously on" recap of episode i of s for the owner,
// who reports app language language.
func (w *recapWorld) postIn(s recapSeries, i int, language string) *httptest.ResponseRecorder {
	w.t.Helper()
	file := s.files[i][0]
	body := fmt.Sprintf(`{"file_id":%q,"kind":"previously","playback_attempt_id":%q,"app_language":%q}`,
		strconv.Itoa(file), w.attempt(dialogueOwner, file, nil), language)
	return do(w.t, w.h, http.MethodPost, "/api/v2/watch/"+s.episodes[i]+"/companion/recaps", body, with(bearer(memberToken), "X-Profile-Id", dialogueOwner))
}

// readIn reads the companion of episode i of s for the owner, who reports app
// language language and, with original, asks for the recap as written.
func (w *recapWorld) readIn(s recapSeries, i int, language string, original bool) translatedSection {
	w.t.Helper()
	path := fmt.Sprintf("%s/companion?file_id=%d&app_language=%s&original=%t", s.episodes[i], s.files[i][0], language, original)
	return decodeAs[translatedCompanion](w.t, w.get(dialogueOwner, path), http.StatusOK).Previously
}

// translationStatuses lists the status of each translation of the recap of
// episode into language.
func (w *recapWorld) translationStatuses(episode, language string) []string {
	w.t.Helper()
	rows, err := w.pool.Query(context.Background(), `SELECT t.status FROM dialogue_recap_translations t
		JOIN dialogue_recaps r ON r.id = t.recap_id WHERE r.episode_id = $1 AND t.language = $2`, episode, language)
	if err != nil {
		w.t.Fatalf("read translations: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			w.t.Fatalf("scan translation: %v", err)
		}
		out = append(out, status)
	}
	if err := rows.Err(); err != nil {
		w.t.Fatalf("read translations: %v", err)
	}
	return out
}

// awaitTranslation waits until the recap of episode i of s is translated into
// language.
func (w *recapWorld) awaitTranslation(s recapSeries, i int, language string) {
	w.t.Helper()
	recapWait(w.t, "the translation to complete", func() bool {
		got := w.translationStatuses(s.episodes[i], language)
		return len(got) == 1 && got[0] == "complete"
	})
}

// rewriteRecap counts a rewrite of the recap of episode: its revision goes up
// by one. It is safe to call from the provider's handler.
func (w *recapWorld) rewriteRecap(episode string) {
	if _, err := w.pool.Exec(context.Background(), `UPDATE dialogue_recaps SET revision = revision + 1 WHERE episode_id = $1`, episode); err != nil {
		w.t.Errorf("rewrite the recap of %s: %v", episode, err)
	}
}

// requireTranslating checks the answer to a request that started a translation:
// 202 with Retry-After, the recap ready and its translation preparing.
func requireTranslating(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusAccepted || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("POST status = %d with Retry-After %q, want 202 with the translation preparing; body %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	got := decodeAs[translatedSection](t, rec, http.StatusAccepted)
	if got.State != "ready" || got.Translation == nil || got.Translation.State != "preparing" {
		t.Fatalf("POST answered %+v, want the recap ready with its translation preparing", got)
	}
}

// TestARecapIsTranslatedIntoTheViewersLanguageOnceDB: a viewer whose app
// language differs from the recap's starts one translation call, which reads
// ready afterwards with the translated text and the recap's own cited lines; a
// second request for it spends nothing.
func TestARecapIsTranslatedIntoTheViewersLanguageOnceDB(t *testing.T) {
	w, s := translationWorld(t)
	written := w.provider.count()
	original := w.readIn(s, 2, "", false)
	if original.State != "ready" || original.Translation != nil || len(original.Bullets) < 2 {
		t.Fatalf("a viewer with no app language reads %+v, want the recap ready, as written, with no translation", original)
	}

	requireTranslating(t, w.postIn(s, 2, "fr"))
	w.awaitTranslation(s, 2, "fr")
	if got := w.provider.count(); got != written+1 {
		t.Fatalf("provider received %d requests for one translation, want %d", got-written, 1)
	}

	again := decodeAs[translatedSection](t, w.postIn(s, 2, "fr"), http.StatusOK)
	if again.Translation == nil || again.Translation.State != "ready" || again.Translation.Language != "fr" {
		t.Fatalf("a request for a stored translation answered %+v, want it ready in fr", again)
	}
	if got := w.provider.count(); got != written+1 {
		t.Fatalf("a request for a stored translation sent %d more requests, want none", got-written-1)
	}

	got := w.readIn(s, 2, "fr", false)
	if got.State != "ready" || got.Language != "en" || got.Translation == nil || got.Translation.State != "ready" || got.Translation.Language != "fr" {
		t.Fatalf("the read answered %+v, want the English recap ready with its translation into fr ready", got)
	}
	if len(got.Bullets) != len(original.Bullets) {
		t.Fatalf("the translation has %d bullets, want the recap's %d", len(got.Bullets), len(original.Bullets))
	}
	for i, b := range got.Bullets {
		if want := recapTranslationPrefix + original.Bullets[i].Text; b.Text != want {
			t.Fatalf("bullet %d text = %q, want the translation %q", i, b.Text, want)
		}
		if !reflect.DeepEqual(b.Line, original.Bullets[i].Line) {
			t.Fatalf("bullet %d cites %+v, want the recap's line %+v", i, b.Line, original.Bullets[i].Line)
		}
	}
}

// TestAnUnsupportedAppLanguageGetsTheOriginalDB: a viewer reporting the en-XA
// pseudo-locale, or no language, is answered the recap as written, with no
// translation member and no provider request.
func TestAnUnsupportedAppLanguageGetsTheOriginalDB(t *testing.T) {
	w, s := translationWorld(t)
	written := w.provider.count()
	for _, language := range []string{"en-XA", ""} {
		got := decodeAs[translatedSection](t, w.postIn(s, 2, language), http.StatusOK)
		if got.State != "ready" || got.Translation != nil {
			t.Fatalf("a request in %q answered %+v, want the recap ready with no translation", language, got)
		}
		if read := w.readIn(s, 2, language, false); read.Translation != nil {
			t.Fatalf("a read in %q answered %+v, want no translation member", language, read)
		}
	}
	if got := w.provider.count(); got != written {
		t.Fatalf("provider received %d requests, want none", got-written)
	}
	if got := w.translationStatuses(s.episodes[2], "en-XA"); len(got) != 0 {
		t.Fatalf("translations of en-XA = %v, want none", got)
	}
}

// TestTheOriginalRecapIsShownOnRequestDB: a read that asks for the original
// shows the recap as written, with no translation member, though a translation
// into the viewer's language is stored.
func TestTheOriginalRecapIsShownOnRequestDB(t *testing.T) {
	w, s := translationWorld(t)
	requireTranslating(t, w.postIn(s, 2, "fr"))
	w.awaitTranslation(s, 2, "fr")
	as := w.readIn(s, 2, "", false)

	got := w.readIn(s, 2, "fr", true)
	if got.Translation != nil || !reflect.DeepEqual(got.Bullets, as.Bullets) {
		t.Fatalf("the read with original=true answered %+v, want the recap as written %+v with no translation", got, as.Bullets)
	}
}

// TestARecapRewrittenAfterItsTranslationReadsNotStartedDB: once the recap is
// written again, the stored translation of its earlier text is not shown; the
// read shows the recap with its translation not started.
func TestARecapRewrittenAfterItsTranslationReadsNotStartedDB(t *testing.T) {
	w, s := translationWorld(t)
	requireTranslating(t, w.postIn(s, 2, "fr"))
	w.awaitTranslation(s, 2, "fr")
	as := w.readIn(s, 2, "", false)

	w.rewriteRecap(s.episodes[2])
	got := w.readIn(s, 2, "fr", false)
	if got.State != "ready" || got.Translation == nil || got.Translation.State != "not_started" {
		t.Fatalf("the read after a rewrite answered %+v, want the recap ready with its translation not_started", got)
	}
	if !reflect.DeepEqual(got.Bullets, as.Bullets) {
		t.Fatalf("the read after a rewrite shows %+v, want the recap as written %+v", got.Bullets, as.Bullets)
	}
}

// TestATranslationIsReleasedWhenItsRecapWasRewrittenDB: a translation whose
// recap is written again while the provider call runs is refused, and its
// claim is released, so the row does not stay writing for a recap that no longer
// exists; the next request translates the new recap.
func TestATranslationIsReleasedWhenItsRecapWasRewrittenDB(t *testing.T) {
	w, s := translationWorld(t)
	var rewrite atomic.Bool
	rewrite.Store(true)
	w.provider.onTranslate = func() {
		if rewrite.Swap(false) {
			w.rewriteRecap(s.episodes[2])
		}
	}
	requireTranslating(t, w.postIn(s, 2, "fr"))
	recapWait(t, "the refused translation's claim to be released", func() bool {
		return len(w.translationStatuses(s.episodes[2], "fr")) == 0
	})

	requireTranslating(t, w.postIn(s, 2, "fr"))
	w.awaitTranslation(s, 2, "fr")
	if got := w.readIn(s, 2, "fr", false); got.Translation == nil || got.Translation.State != "ready" {
		t.Fatalf("the read after the new translation answered %+v, want its translation ready", got)
	}
}

// TestAProfilesAppLanguageTranslatesTheRecapDB: a viewer whose profile sets
// the app language, and whose client reports none, has the recap translated
// into it, and the profile's language wins over the one a request reports.
func TestAProfilesAppLanguageTranslatesTheRecapDB(t *testing.T) {
	w, s := translationWorld(t, withAppLanguage(t, "fr"))
	written := w.provider.count()
	before := w.readIn(s, 2, "", false)
	if before.State != "ready" || before.Translation == nil || before.Translation.State != "not_started" || before.Translation.Language != "fr" {
		t.Fatalf("a read with no app_language answered %+v, want the English recap ready with its translation into fr not_started", before)
	}

	requireTranslating(t, w.postIn(s, 2, ""))
	w.awaitTranslation(s, 2, "fr")
	if got := w.provider.count(); got != written+1 {
		t.Fatalf("provider received %d requests for one translation, want %d", got-written, 1)
	}

	got := w.readIn(s, 2, "de", false)
	if got.Translation == nil || got.Translation.State != "ready" || got.Translation.Language != "fr" {
		t.Fatalf("a read reporting de answered %+v, want the profile's language fr, its translation ready", got)
	}
	if len(got.Bullets) == 0 || !strings.HasPrefix(got.Bullets[0].Text, recapTranslationPrefix) {
		t.Fatalf("a read reporting de shows %+v, want the translation", got.Bullets)
	}
	if n := w.provider.count(); n != written+1 {
		t.Fatalf("a read reporting de sent %d more requests, want none", n-written-1)
	}
}

// TestAProfileInTheRecapsLanguageGetsTheOriginalDB: a viewer whose profile app
// language is a variant of the recap's own language, pt-BR on a Portuguese
// recap, is answered the recap as written with no translation and no provider
// request.
func TestAProfileInTheRecapsLanguageGetsTheOriginalDB(t *testing.T) {
	w, s := portugueseWorld(t, withAppLanguage(t, "pt-BR"))
	written := w.provider.count()

	read := w.readIn(s, 2, "", false)
	if read.State != "ready" || read.Language != "pt" || read.Translation != nil {
		t.Fatalf("a read answered %+v, want the Portuguese recap as written with no translation", read)
	}
	rec := w.postIn(s, 2, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200 with the recap as written; body %s", rec.Code, rec.Body.String())
	}
	if got := decodeAs[translatedSection](t, rec, http.StatusOK); got.Translation != nil || got.Language != "pt" {
		t.Fatalf("POST answered %+v, want the Portuguese recap as written with no translation", got)
	}
	if got := w.provider.count(); got != written {
		t.Fatalf("provider received %d requests, want none", got-written)
	}
	if got := w.translationStatuses(s.episodes[2], "pt-BR"); len(got) != 0 {
		t.Fatalf("translations into pt-BR = %v, want none", got)
	}
}

// TestAnOpenedEpisodeIsTranslatedOnceDB: opening an episode the recap covers
// translates what is noted in it in one call; every later read and request in
// that language reuses it, and an episode the recap does not cover is refused.
func TestAnOpenedEpisodeIsTranslatedOnceDB(t *testing.T) {
	w, s := translationWorld(t)
	file := s.files[2][0]
	type page struct {
		Items []struct {
			Episode struct{ ID string } `json:"episode"`
			Events  []translatedBullet  `json:"events"`

			Translation *struct{ State, Language string } `json:"translation"`
		} `json:"items"`
	}
	read := func(original bool) (string, string) {
		t.Helper()
		got := decodeAs[page](t, w.get(dialogueOwner, fmt.Sprintf("%s/companion/earlier?file_id=%d&recapped=true&app_language=fr&original=%t", s.id, file, original)), http.StatusOK)
		if len(got.Items) != 2 || got.Items[1].Episode.ID != s.episodes[0] || len(got.Items[1].Events) == 0 {
			t.Fatalf("recapped episodes = %+v, want episodes 2 and 1 with events", got.Items)
		}
		state := ""
		if tr := got.Items[1].Translation; tr != nil {
			state = tr.State
		}
		return state, got.Items[1].Events[0].Text
	}
	open := func(episode string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"file_id":%q,"kind":"episode","episode_id":%q,"playback_attempt_id":%q,"app_language":"fr"}`,
			strconv.Itoa(file), episode, w.attempt(dialogueOwner, file, nil))
		return do(t, w.h, http.MethodPost, "/api/v2/watch/"+s.episodes[2]+"/companion/recaps", body, with(bearer(memberToken), "X-Profile-Id", dialogueOwner))
	}

	calls := w.provider.count()
	if state, _ := read(false); state != "not_started" {
		t.Fatalf("translation before the episode is opened = %q, want not_started", state)
	}
	if rec := open(s.episodes[0]); rec.Code != http.StatusAccepted || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("opening an episode answers %d with Retry-After %q, want 202 with one", rec.Code, rec.Header().Get("Retry-After"))
	}
	recapWait(t, "the episode's translation", func() bool { state, _ := read(false); return state == "ready" })
	if _, text := read(false); !strings.HasPrefix(text, recapTranslationPrefix) {
		t.Fatalf("the opened episode reads %q, want it translated", text)
	}
	if state, text := read(true); state != "" || strings.HasPrefix(text, recapTranslationPrefix) {
		t.Fatalf("the original reads %q with translation %q, want it as written", text, state)
	}
	if rec := open(s.episodes[0]); rec.Code != http.StatusOK {
		t.Fatalf("opening it again answers %d, want 200", rec.Code)
	}
	if got := w.provider.count() - calls; got != 1 {
		t.Fatalf("%d provider calls for one opened episode, want 1", got)
	}
	requireProblemAt(t, requireProblem(t, open(s.episodes[2]), TypeValidationFailed), "body.episode_id", codeInvalid)
}
