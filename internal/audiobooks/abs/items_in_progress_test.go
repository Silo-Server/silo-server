package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// inProgressStubMediaStore backs the /me/items-in-progress shape tests.
type inProgressStubMediaStore struct {
	noopMediaStore
	libs []AudiobookLibrary
	byID map[string]*models.MediaItem
}

func (s *inProgressStubMediaStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return s.libs, nil
}

func (s *inProgressStubMediaStore) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := make(map[string]*models.MediaItem, len(ids))
	for _, id := range ids {
		if it, ok := s.byID[id]; ok {
			out[id] = it
		}
	}
	return out, nil
}

// listedProgressStore returns fixed rows from ListProgressForAudiobooks and
// looks single rows up among them.
type listedProgressStore struct {
	fakeProgressStore
	rows []ProgressRow
	err  error
}

func (s *listedProgressStore) ListProgressForAudiobooks(context.Context, string, string, int) ([]ProgressRow, error) {
	return s.rows, s.err
}

// progressHandler serves one visible book ("seen") with saved progress, plus
// a progress row for a book the caller cannot see ("hidden").
func progressHandler() *Handler {
	seen := &models.MediaItem{ContentID: "seen", Type: "audiobook", Title: "Seen"}
	return New(Dependencies{
		MediaStore: &inProgressStubMediaStore{byID: map[string]*models.MediaItem{"seen": seen}},
		ProgressStore: &listedProgressStore{rows: []ProgressRow{
			{UserID: "1", ContentID: "seen", CurrentSeconds: 123.5, DurationSeconds: 600, ProgressPct: 0.2, HideFromContinue: true, UpdatedAt: time.Unix(100, 0)},
			{UserID: "1", ContentID: "hidden", CurrentSeconds: 50, DurationSeconds: 600, ProgressPct: 0.1, UpdatedAt: time.Unix(90, 0)},
		}},
	})
}

func progressItemIDs(t *testing.T, raw any) []string {
	t.Helper()
	rows, ok := raw.([]any)
	if !ok {
		t.Fatalf("mediaProgress = %#v, want an array", raw)
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.(map[string]any)["libraryItemId"].(string))
	}
	return ids
}

// The user object carries the caller's progress rows, like real ABS
// User.toOldJSONForBrowser, so clients that seed resume positions from login
// or /me see them; rows for books outside the caller's access are dropped.
func TestUserObjectCarriesAccessibleMediaProgress(t *testing.T) {
	h := progressHandler()

	rec := dispatchABSWithParams(http.MethodGet, "/api/me", nil, nil, "1", "p1", h.handleMe)
	if rec.Code != http.StatusOK {
		t.Fatalf("/me status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if got := progressItemIDs(t, me["mediaProgress"]); !slices.Equal(got, []string{"seen"}) {
		t.Errorf("/me mediaProgress items = %v, want [seen]", got)
	} else if row := me["mediaProgress"].([]any)[0].(map[string]any); row["hideFromContinueListening"] != true || row["mediaItemType"] != "book" {
		t.Errorf("/me mediaProgress row = %v, want the stored hide flag and mediaItemType book", row)
	}

	env := h.loginEnvelope(t.Context(), ctxAuth{UserID: "1", ProfileID: "p1"}, "Reader", &loginTokens{access: "a", refresh: "r"})
	b, _ := json.Marshal(envelopeUser(t, env).MediaProgress)
	var loginProgress any
	_ = json.Unmarshal(b, &loginProgress)
	if got := progressItemIDs(t, loginProgress); !slices.Equal(got, []string{"seen"}) {
		t.Errorf("login user.mediaProgress items = %v, want [seen]", got)
	}
}
