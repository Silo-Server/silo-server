package apiv2

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeAdminProfileSections keeps one override set per profile of account 7
// and refuses a profile it does not hold, the way *handlers.SectionHandler
// answers for a profile of another account.
type fakeAdminProfileSections struct {
	rows       map[string][]userstore.SectionOverride
	lastQuery  handlers.SectionOverridesQuery
	lastViewer access.Scope
	lastWrites []handlers.SectionOverrideWrite
	writes     int
}

func fixtureAdminProfileSections() *fakeAdminProfileSections {
	return &fakeAdminProfileSections{rows: map[string][]userstore.SectionOverride{
		"p-owner": fixtureSectionOverrides(),
		"p-kid":   {{ID: "o-kid", ProfileID: "p-kid", Scope: "home", SectionID: "s-continue", Hidden: true}},
	}}
}

func (f *fakeAdminProfileSections) target(q handlers.SectionOverridesQuery) error {
	f.lastQuery = q
	if _, ok := f.rows[q.ProfileID]; !ok || q.UserID != 7 {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Profile not found"}
	}
	return nil
}

func (f *fakeAdminProfileSections) ListAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	if err := f.target(q); err != nil {
		return nil, err
	}
	return f.rows[q.ProfileID], nil
}

func (f *fakeAdminProfileSections) SaveAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, _ []string, writes []handlers.SectionOverrideWrite) error {
	if err := f.target(q); err != nil {
		return err
	}
	f.lastViewer = viewer
	f.lastWrites = writes
	f.writes++
	rows := make([]userstore.SectionOverride, 0, len(writes))
	for _, w := range writes {
		rows = append(rows, userstore.SectionOverride{ID: w.ID, ProfileID: q.ProfileID, Scope: q.Scope, SectionID: w.SectionID, Position: w.Position, Hidden: w.Hidden})
	}
	f.rows[q.ProfileID] = rows
	return nil
}

func (f *fakeAdminProfileSections) ResetAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) error {
	if err := f.target(q); err != nil {
		return err
	}
	f.writes++
	f.rows[q.ProfileID] = []userstore.SectionOverride{}
	return nil
}

func (f *fakeAdminProfileSections) ResolveAccountProfileSectionSettings(_ context.Context, q handlers.SectionOverridesQuery, _ *int) ([]sections.ResolvedSection, error) {
	if err := f.target(q); err != nil {
		return nil, err
	}
	return []sections.ResolvedSection{
		{ID: "s-continue", SectionType: "continue_watching", Title: "Continue Watching", DefaultTitle: "Continue Watching", ItemLimit: 20, Position: 0, Customized: true, Hidden: true},
		{ID: "u-gems", SectionType: "hidden_gems", Title: "Hidden gems", ItemLimit: 12, Position: 1, IsCustom: true, Config: json.RawMessage(`{"library_ids":[3]}`)},
	}, nil
}

func (f *fakeAdminProfileSections) GetAccountProfileSectionBaseline(_ context.Context, q handlers.SectionOverridesQuery, _ *int, viewer access.Scope) (handlers.ProfileSectionBaseline, error) {
	panic("unused")
}

// PreviewAccountProfileSection refuses a row naming c-other, a collection the
// profile cannot see, as the section handler does.
func (f *fakeAdminProfileSections) PreviewAccountProfileSection(_ context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, req handlers.AdminSectionPreviewRequest) (handlers.AdminSectionPreviewResult, error) {
	panic("unused")
}
