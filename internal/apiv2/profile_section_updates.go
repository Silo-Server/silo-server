package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// ProfileSectionUpdates is the profile's updates switch and what waits behind
// it.
type ProfileSectionUpdates struct {
	Enabled  bool                   `json:"enabled" doc:"Whether the administrator's changes to Home and the library pages reach this profile. False keeps every page as the server defined it at frozen_at; what the rows show still refreshes, library access still applies, and a library added later has a live page" example:"true"`
	FrozenAt *Instant               `json:"frozen_at,omitempty" doc:"When updates were turned off; present only while enabled is false, and absent when the pages the profile kept cannot be read" example:"2026-01-02T03:04:05.000Z"`
	Pending  *PendingSectionUpdates `json:"pending,omitempty" doc:"What turning updates on would change; present only while enabled is false. Absent when the pages the profile kept cannot be read: what waits is then unknown, not nothing, and turning updates on is the way out"`
}

// PendingSectionUpdates lists the pages with waiting changes.
type PendingSectionUpdates struct {
	Pages []PendingSectionPage `json:"pages" nullable:"false" doc:"Home first, then libraries in display order; only pages with changes, and empty when nothing waits"`
}

// PendingSectionPage is one page's waiting changes. It counts only server
// sections the profile may see. An edit that a locked section ignores and the
// profile's own sections are no change.
type PendingSectionPage struct {
	Scope     string                 `json:"scope" doc:"The page: home or library" example:"library"`
	LibraryID ID                     `json:"library_id,omitempty" doc:"The library; absent for home" example:"3"`
	Name      string                 `json:"name" doc:"The library's name; empty for home, which a client names itself" example:"Movies"`
	New       []PendingSectionUpdate `json:"new" nullable:"false" doc:"Sections the profile would get"`
	Changed   []PendingSectionUpdate `json:"changed" nullable:"false" doc:"Sections the administrator edited or moved, described as they would become"`
	Removed   []PendingSectionUpdate `json:"removed" nullable:"false" doc:"Sections that would go, locked ones included"`
}

// PendingSectionUpdate names one section of a pending change.
type PendingSectionUpdate struct {
	ID          string `json:"id" example:"s-continue-watching"`
	SectionType string `json:"section_type" doc:"The recipe; the set is extensible" example:"continue_watching"`
	Title       string `json:"title" doc:"The title this profile would see, or sees now for a removed section" example:"Continue Watching"`
	Hidden      bool   `json:"hidden" doc:"Hidden by the profile, so the change does not show on the page" example:"false"`
	Locked      bool   `json:"locked" doc:"Locked by the profile's changes" example:"false"`
	// The fields below describe a changed section and are absent on the others.
	Changes       []string              `json:"changes,omitempty" doc:"On a changed section, what changes for this profile: title, item_limit, options (its config), hero or position. The set is extensible: a client skips a value it does not know, and names just the section when it is left with none" example:"[\"item_limit\"]"`
	ItemLimit     int                   `json:"item_limit,omitempty" doc:"The new item limit; present only when changes has item_limit" example:"40"`
	Featured      *bool                 `json:"featured,omitempty" doc:"Whether the section becomes the page's hero (true) or stops being it (false); present only when changes has hero" example:"true"`
	PreviousTitle *PendingPreviousTitle `json:"previous_title,omitempty" doc:"The title this profile sees now; present only when changes has title"`
	SectionTitleKey
}

// PendingPreviousTitle is a changed section's title before the change.
type PendingPreviousTitle struct {
	Title string `json:"title" example:"Top Rated"`
	SectionTitleKey
}

// ProfileSectionUpdatesOutput is the response of both operations.
type ProfileSectionUpdatesOutput struct {
	Body ProfileSectionUpdates
}

// ProfileSectionUpdatesWrite is the setProfileSectionUpdates body.
type ProfileSectionUpdatesWrite struct {
	Enabled bool `json:"enabled" doc:"True deletes the kept pages and brings every waiting change; locked sections, moves and the profile's own sections stay. False keeps the pages as they are now, and changes nothing when updates are already off" example:"false"`
}

// ProfileSectionUpdatesInput is the setProfileSectionUpdates request.
type ProfileSectionUpdatesInput struct {
	Body ProfileSectionUpdatesWrite
}

func (reg *Registry) registerProfileSectionUpdates() {
	const path = Prefix + "/profile/section-updates"
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, path, "getProfileSectionUpdates", "profile_sections",
			"Get whether the acting profile gets the server's page updates, and what waits while it does not."),
		Class:         ClassProfileScoped,
		ServiceBacked: true,
		Origins:       grantedHomeRead,
	}, reg.getProfileSectionUpdates)

	set := humaOp(http.MethodPut, path, "setProfileSectionUpdates", "profile_sections",
		"Turn the server's page updates on or off for the acting profile.")
	// 409 conflict: the server's pages are too large to keep a copy of.
	set.Errors = []int{http.StatusConflict}
	Register(reg, Operation{
		Operation:      set,
		Class:          ClassProfileScoped,
		DemoRestricted: true,
		RetrySafety:    RetrySafetyNaturalIdempotent,
		ServiceBacked:  true,
		Origins:        grantedRefusedOtherDevicesShow,
	}, reg.setProfileSectionUpdates)
}

func (reg *Registry) getProfileSectionUpdates(ctx context.Context, _ *struct{}) (*ProfileSectionUpdatesOutput, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	updates, err := reg.deps.ProfileSections.GetSectionUpdates(ctx, claims.UserID, profileFrom(ctx), handlers.AccessFilterFromContext(ctx, ""))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &ProfileSectionUpdatesOutput{Body: profileSectionUpdatesOf(updates)}, nil
}

func (reg *Registry) setProfileSectionUpdates(ctx context.Context, in *ProfileSectionUpdatesInput) (*ProfileSectionUpdatesOutput, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if err := reg.deps.ProfileSections.SetSectionUpdates(ctx, claims.UserID, profileFrom(ctx), in.Body.Enabled); err != nil {
		return nil, serviceProblem(err)
	}
	return reg.getProfileSectionUpdates(ctx, nil)
}

func profileSectionUpdatesOf(updates handlers.SectionUpdates) ProfileSectionUpdates {
	if updates.Enabled {
		return ProfileSectionUpdates{Enabled: true}
	}
	if updates.Unreadable {
		return ProfileSectionUpdates{}
	}
	pages := make([]PendingSectionPage, 0, len(updates.Pending))
	for _, page := range updates.Pending {
		var libraryID ID
		if page.LibraryID != nil {
			libraryID = ID(strconv.Itoa(*page.LibraryID))
		}
		pages = append(pages, PendingSectionPage{
			Scope: page.Scope, LibraryID: libraryID, Name: page.Name,
			New: pendingSectionUpdatesOf(page.New), Changed: changedSectionUpdatesOf(page.Changed), Removed: pendingSectionUpdatesOf(page.Removed),
		})
	}
	return ProfileSectionUpdates{FrozenAt: new(NewInstant(updates.FrozenAt)), Pending: &PendingSectionUpdates{Pages: pages}}
}

func pendingSectionUpdatesOf(rows []sections.ResolvedSection) []PendingSectionUpdate {
	out := make([]PendingSectionUpdate, 0, len(rows))
	for _, s := range rows {
		out = append(out, pendingSectionUpdateOf(s))
	}
	return out
}

func pendingSectionUpdateOf(s sections.ResolvedSection) PendingSectionUpdate {
	return PendingSectionUpdate{
		ID: s.ID, SectionType: string(s.SectionType), Title: s.Title, Hidden: s.Hidden, Locked: s.Locked,
		SectionTitleKey: sectionTitleKeyOf(s.TitleKey, s.TitleArgs),
	}
}

func changedSectionUpdatesOf(rows []sections.ChangedRow) []PendingSectionUpdate {
	out := make([]PendingSectionUpdate, 0, len(rows))
	for _, row := range rows {
		update := pendingSectionUpdateOf(row.ResolvedSection)
		for _, change := range row.Changes {
			update.Changes = append(update.Changes, string(change))
			switch change {
			case sections.RowChangeTitle:
				update.PreviousTitle = &PendingPreviousTitle{Title: row.Before.Title, SectionTitleKey: sectionTitleKeyOf(row.Before.TitleKey, row.Before.TitleArgs)}
			case sections.RowChangeItemLimit:
				update.ItemLimit = row.ItemLimit
			case sections.RowChangeHero:
				update.Featured = new(row.Featured)
			}
		}
		out = append(out, update)
	}
	return out
}
