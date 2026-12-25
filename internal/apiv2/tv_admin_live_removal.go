package apiv2

import (
	"context"
	"net/http"
)

// What a lower removal window would make due, for the confirmation an
// administrator saves it past.

// AdminTVSourceRemovalDueInput asks what a window would make due.
type AdminTVSourceRemovalDueInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
	Days     int    `query:"remove_unlisted_after_days" required:"true" minimum:"0" maximum:"365" doc:"The window to count under, in days, as remove_unlisted_after_days takes it"`
}

// AdminTVSourceRemovalDue is what a window would make due.
type AdminTVSourceRemovalDue struct {
	RemovalDueCount int `json:"removal_due_count" minimum:"0" doc:"Channels the source no longer lists that it would remove under this window by its second successful refresh from now, counted as removal_due_count of the source is"`
}
type AdminTVSourceRemovalDueOutput struct{ Body AdminTVSourceRemovalDue }

func registerAdminTVSourceRemovalDue(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasSources, http.MethodGet, "/sources/{source_id}/removal-due", "getAdminTVSourceRemovalDue",
		"Count the channels a live source no longer lists that a removal window of remove_unlisted_after_days would make due: those it would remove by its second successful refresh from now. Saving a different window stops the removal count, so the first refresh after the save removes nothing. It changes nothing; the source page asks it before saving a lower window.",
		http.StatusNotFound),
		func(ctx context.Context, in *AdminTVSourceRemovalDueInput) (*AdminTVSourceRemovalDueOutput, error) {
			svc := reg.deps.AdminTVSources
			due, err := svc.RemovalDueAt(ctx, in.SourceID, in.Days)
			if err != nil {
				return nil, liveProblem(err, adminTVSourceNoun)
			}
			return &AdminTVSourceRemovalDueOutput{Body: AdminTVSourceRemovalDue{RemovalDueCount: due}}, nil
		})
}
