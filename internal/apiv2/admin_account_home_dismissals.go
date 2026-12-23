package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// The administrator's view of one profile's home dismissals: the cards it
// hid from Continue Watching and Next Up and the shows it dropped, with the
// same surfaces, bodies and validation as dismissHomeItem and
// undismissHomeItem, addressed by account and profile. A dropped show must be
// one the profile can see, judged by its own browsing scope, never the
// administrator's. Watch provider sync and the user-state events name the
// profile; audit records name the administrator.

// AdminHomeDismissalInput names one dismissal of a profile of an account.
type AdminHomeDismissalInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	HomeDismissalInput
}

// AdminHomeDismissalUpsertInput is the dismissAdminUserProfileHomeItem
// request.
type AdminHomeDismissalUpsertInput struct {
	AdminHomeDismissalInput
	Body HomeDismissal
}

// AdminProfileHomeDismissal is one dismissal that currently hides something
// from a profile's home, with the surface and item undismissAdminUserProfileHomeItem
// takes to restore it.
type AdminProfileHomeDismissal struct {
	Surface           string   `json:"surface" enum:"continue_watching,next_up" doc:"The home surface the dismissal hides the card from; with item_id, the path undismissAdminUserProfileHomeItem takes. A dropped series leaves both rows and names next_up; undismissing it with either surface undrops it" example:"continue_watching"`
	ItemID            string   `json:"item_id" doc:"Content id of the dismissed card, or of the dropped series" example:"movie:heat-1995"`
	SeriesID          string   `json:"series_id,omitempty" doc:"The series a Next Up card belongs to, or the dropped series; absent for a Continue Watching card of a movie" example:"series:severance"`
	ProgressUpdatedAt *Instant `json:"progress_updated_at,omitempty" doc:"Continue Watching only: the progress stamp the dismissal holds for. Playing the item again ends the dismissal"`
	DismissedAt       Instant  `json:"dismissed_at" doc:"When the card was dismissed or the series dropped" example:"2026-01-02T03:04:05.678Z"`
	DroppedSeries     bool     `json:"dropped_series" doc:"The profile dropped this series: none of its cards show in Continue Watching or Next Up until the profile watches an episode again or the drop is undone" example:"false"`
}

// AdminProfileHomeDismissalListOutput is the listAdminUserProfileHomeDismissals
// response.
type AdminProfileHomeDismissalListOutput struct {
	Body Collection[AdminProfileHomeDismissal]
}

// AdminHomeDismissalLister is the slice of *handlers.HomeDismissalHandler the
// dismissal list uses, reached through Dependencies.HomeDismissals.
type AdminHomeDismissalLister interface {
	ListHomeDismissals(ctx context.Context, userID int, profileID string) ([]handlers.HomeDismissalView, error)
}

const adminHomeDismissalPath = adminProfilePath + "/home/dismissals/{surface}/{item_id}"

func registerAdminHomeDismissals(reg *Registry) {
	list := adminAccountOperation(http.MethodGet, adminProfilePath+"/home/dismissals", "listAdminUserProfileHomeDismissals", false)
	list.Summary = "List what one profile hid from its Continue Watching and Next Up."
	list.Description = "The dismissals that hide cards from the profile's home, newest first: Continue Watching cards while the item has not been played since (playing it again ends the dismissal), Next Up card dismissals (each hides its card only while that episode is still the show's next one), and the shows the profile dropped, which leave both rows until the profile watches an episode again. Ended dismissals and drops are left out. Each row's surface and item_id are what undismissAdminUserProfileHomeItem takes to restore it. The list is complete, never paged. 404 not_found when the account does not exist or the profile does not belong to it. A read: open to every acting administrator, no Owner rule applies."
	Register(reg, list, func(ctx context.Context, in *AdminProfileInput) (*AdminProfileHomeDismissalListOutput, error) {
		svc, ok := reg.deps.HomeDismissals.(AdminHomeDismissalLister)
		if !ok {
			return nil, unavailable("home dismissal")
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{})
		if p != nil {
			return nil, p
		}
		views, err := svc.ListHomeDismissals(ctx, t.UserID, t.ProfileID)
		if err != nil {
			return nil, serviceProblem(err)
		}
		items := make([]AdminProfileHomeDismissal, 0, len(views))
		for _, v := range views {
			row := AdminProfileHomeDismissal{Surface: v.Surface, ItemID: v.ItemID, SeriesID: v.SeriesID, DismissedAt: NewInstant(v.DismissedAt), DroppedSeries: v.DroppedSeries}
			if v.ProgressUpdatedAt != nil {
				row.ProgressUpdatedAt = new(NewInstant(*v.ProgressUpdatedAt))
			}
			items = append(items, row)
		}
		return &AdminProfileHomeDismissalListOutput{Body: NewCollection(items)}, nil
	})

	dismiss := adminAccountOperation(http.MethodPut, adminHomeDismissalPath, "dismissAdminUserProfileHomeItem", false)
	dismiss.Summary = "Hide a card from one profile's Continue Watching or Next Up."
	dismiss.Description = "Takes the dismissHomeItem body and applies it to the profile, as dismissHomeItem does for the acting profile: repeating it refreshes the dismissal, and dismissing an episode or series drops the whole show from both rows until the profile watches it again or the dismissal is undone, and sends the drop to the profile's watch providers that sync dropped shows. A dropped show the profile cannot see is 404 not_found, as is a profile that does not belong to the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise)."
	dismiss.DefaultStatus = http.StatusNoContent
	dismiss.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, dismiss, func(ctx context.Context, in *AdminHomeDismissalUpsertInput) (*struct{}, error) {
		svc, p := reg.homeDismissals()
		if p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{Write: true})
		if p != nil {
			return nil, p
		}
		cmd := homeDismissalCommand(t.UserID, t.ProfileID, in.HomeDismissalInput, in.Body)
		cmd.Access = new(t.Filter())
		if err := svc.DismissHomeItem(ctx, cmd); err != nil {
			return nil, libraryProblem(err)
		}
		return nil, nil
	})

	undismiss := adminAccountOperation(http.MethodDelete, adminHomeDismissalPath, "undismissAdminUserProfileHomeItem", false)
	undismiss.Summary = "Show a card one profile dismissed again."
	undismiss.Description = "As undismissHomeItem does for the acting profile: an item that was not dismissed is left as is, and for an episode or series the show is undropped. 404 not_found when the profile does not belong to the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise)."
	undismiss.DefaultStatus = http.StatusNoContent
	undismiss.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, undismiss, func(ctx context.Context, in *AdminHomeDismissalInput) (*struct{}, error) {
		svc, p := reg.homeDismissals()
		if p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{Write: true})
		if p != nil {
			return nil, p
		}
		if err := svc.UndismissHomeItem(ctx, t.UserID, t.ProfileID, in.Surface, in.ItemID); err != nil {
			return nil, serviceProblem(err)
		}
		return nil, nil
	})
}
