package apiv2

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// The administrator's management of one account's household profiles: the
// same bodies, validation and writes as the profiles operations, addressed by
// account instead of by the signed-in household. The household-manager check
// does not apply; the acting-admin check and the Owner rules replace it. That is how an
// administrator resets a forgotten local profile PIN, including the primary
// profile's: updateAdminUserProfile with "pin": null removes it, and a new
// value replaces it. Writes are audited like every /admin mutation.

// AdminProfileInput addresses one profile of an account.
type AdminProfileInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
}

// AdminProfileCreateInput is the createAdminUserProfile request.
type AdminProfileCreateInput struct {
	ID   ID `path:"id" doc:"The account" example:"7"`
	Body ProfileCreate
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// AdminProfileUpdateInput is the updateAdminUserProfile request.
type AdminProfileUpdateInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	Body      ProfileUpdate
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// AdminProfileAvatarUploadInput is the uploadAdminUserProfileAvatar request.
type AdminProfileAvatarUploadInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	RawBody   huma.MultipartFormFiles[AdminProfileAvatarForm]
}

// AdminProfileAvatarForm is the uploadAdminUserProfileAvatar multipart form,
// the uploadProfileAvatar form under its own name: the contract names each
// operation's form schema once.
type AdminProfileAvatarForm ProfileAvatarForm

const adminProfilePath = "/{id}/profiles/{profile_id}"

func registerAdminProfiles(reg *Registry) {
	get := adminAccountOperation(http.MethodGet, adminProfilePath, "getAdminUserProfile", false)
	get.Summary = "Get one profile of an account."
	get.Description = "The profile as listProfiles reports it to its own household. 404 not_found when the profile does not belong to the account."
	Register(reg, get, func(ctx context.Context, in *AdminProfileInput) (*ProfileOutput, error) {
		svc, id, p := reg.adminProfilesTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		view, err := svc.GetProfile(ctx, id, in.ProfileID)
		if err != nil {
			return nil, profileProblem(err)
		}
		return profileOutputOf(view)
	})

	create := adminAccountOperation(http.MethodPost, "/{id}/profiles", "createAdminUserProfile", false)
	create.Summary = "Create a profile on an account."
	create.Description = "Takes the createProfile body. A household already at the account's profile limit, or a name another profile on the account uses, is 409 conflict. The first profile on an account becomes its primary profile. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise): a primary profile's PIN guards that account's admin access."
	create.DefaultStatus = http.StatusCreated
	create.Errors = append(create.Errors, http.StatusConflict)
	Register(reg, create, func(ctx context.Context, in *AdminProfileCreateInput) (*ProfileCreatedOutput, error) {
		svc, id, p := reg.adminProfilesTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		req, p := reg.profileCreateRequest(ctx, in.RawBody, in.Body)
		if p != nil {
			return nil, p
		}
		view, err := svc.CreateProfile(ctx, handlers.ProfileCreateCommand{UserID: id, Request: req, AccountAdmin: true})
		if err != nil {
			return nil, profileProblem(err)
		}
		profile, p := profileOf(view)
		if p != nil {
			return nil, p
		}
		return &ProfileCreatedOutput{Location: Prefix + "/admin/users/" + string(in.ID) + "/profiles/" + string(profile.ID), Body: profile}, nil
	})

	update := adminAccountOperation(http.MethodPatch, adminProfilePath, "updateAdminUserProfile", false)
	update.ReviewsLiveAccess = true
	update.Summary = "Update one profile of an account; omitted members are unchanged."
	update.Description = "Takes the updateProfile body. Only the account can change a synced PIN. Supplying pin for a synced profile returns 403 permission_denied. For a local profile, \"pin\": null removes the profile's PIN and a new value replaces it; either ends the profile tokens issued for the old PIN and clears its wrong-attempt lockout. A name another profile on the account uses is 409 conflict. Only an update that changes avatar takes the account's avatar lock: while another write on the account's avatars holds it for 30 seconds, the update changes nothing and answers 503 dependency_unavailable with Retry-After: 30; repeat it then. 404 not_found when the profile does not belong to the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise): a primary profile's PIN guards that account's admin access."
	update.Errors = append(update.Errors, http.StatusConflict)
	Register(reg, update, func(ctx context.Context, in *AdminProfileUpdateInput) (*ProfileOutput, error) {
		svc, id, p := reg.adminProfilesTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		req, p := reg.profileUpdateRequest(ctx, in.RawBody, in.Body)
		if p != nil {
			return nil, p
		}
		view, err := svc.UpdateProfile(ctx, handlers.ProfileUpdateCommand{UserID: id, ProfileID: in.ProfileID, Request: req, AccountAdmin: true})
		if err != nil {
			return nil, profileProblem(err)
		}
		return profileOutputOf(view)
	})

	del := adminAccountOperation(http.MethodDelete, adminProfilePath, "deleteAdminUserProfile", false)
	del.Summary = "Delete one profile of an account."
	del.Description = "Removes the profile and its per-profile data, as deleteProfile does. The primary profile cannot be deleted (409 conflict); delete the account instead. The delete takes the account's avatar lock: while another write on the account's avatars holds it for 30 seconds, nothing is deleted and the answer is 503 dependency_unavailable with Retry-After: 30; repeat it then. 404 not_found when the profile does not belong to the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise): a primary profile's PIN guards that account's admin access."
	del.DefaultStatus = http.StatusNoContent
	del.Errors = append(del.Errors, http.StatusConflict)
	Register(reg, del, func(ctx context.Context, in *AdminProfileInput) (*struct{}, error) {
		svc, id, p := reg.adminProfilesTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		if err := svc.DeleteProfile(ctx, handlers.ProfileDeleteCommand{UserID: id, ProfileID: in.ProfileID, AccountAdmin: true}); err != nil {
			return nil, profileProblem(err)
		}
		return nil, nil
	})

	upload := adminAccountOperation(http.MethodPut, adminProfilePath+"/avatar", "uploadAdminUserProfileAvatar", false)
	upload.Summary = "Replace one profile's avatar with an uploaded image."
	upload.Description = "Takes the uploadProfileAvatar multipart form (part `avatar`: JPEG, PNG or WebP, at most 10 MiB; the whole request, framing included, at most 11 MiB) and answers the profile, as uploadProfileAvatar does for the signed-in account. An unsupported or unreadable image is 422 validation_failed at body.avatar, a larger file 413, and a server with no avatar store 503 dependency_unavailable. The upload takes the account's avatar lock: while another write on the account's avatars holds it for 30 seconds, the avatar is not changed and the answer is 503 dependency_unavailable with Retry-After: 30; repeat it then. 404 not_found when the profile does not belong to the account, and for an upload that waited behind the deletion of the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise)."
	upload.MaxBodyBytes = maxAvatarFormBytes
	Register(reg, upload, func(ctx context.Context, in *AdminProfileAvatarUploadInput) (*ProfileOutput, error) {
		id, p := reg.adminProfileWriteTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		return reg.putProfileAvatar(ctx, handlers.ProfileAvatarUpload{UserID: id, ProfileID: in.ProfileID, AccountAdmin: true}, (*ProfileAvatarForm)(in.RawBody.Data()))
	})

	clearAvatar := adminAccountOperation(http.MethodDelete, adminProfilePath+"/avatar", "deleteAdminUserProfileAvatar", false)
	clearAvatar.Summary = "Remove one profile's uploaded avatar."
	clearAvatar.Description = "Removes the profile's uploaded avatar, as deleteProfileAvatar does for the signed-in account; a preset avatar is left as is, and a profile with no upload is unchanged. Not retried automatically: a delayed retry would remove an avatar uploaded after the first success. It takes the account's avatar lock: while another write on the account's avatars holds it for 30 seconds, nothing changes and the answer is 503 dependency_unavailable with Retry-After: 30. Nothing changed, so a retry removes whatever upload is current when it runs, including one made after the 503. 404 not_found when the profile does not belong to the account. Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise)."
	clearAvatar.DefaultStatus = http.StatusNoContent
	Register(reg, clearAvatar, func(ctx context.Context, in *AdminProfileInput) (*struct{}, error) {
		id, p := reg.adminProfileWriteTarget(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		if _, err := reg.deps.Profiles.DeleteAvatar(ctx, handlers.ProfileAvatarDeleteCommand{UserID: id, ProfileID: in.ProfileID, AccountAdmin: true}); err != nil {
			return nil, profileProblem(err)
		}
		return nil, nil
	})
}

// adminProfileWriteTarget resolves the addressed account for a profile
// service write that has no administrator path of its own (the avatar
// writes): 404 when the account does not exist, 403 when the Owner rules
// refuse. The service finds the profile only in that account's store.
func (reg *Registry) adminProfileWriteTarget(ctx context.Context, rawID ID) (int, *Problem) {
	if reg.deps.Profiles == nil {
		return 0, unavailable("profile")
	}
	view, p := reg.adminTargetAccount(ctx, rawID, true)
	if p != nil {
		return 0, p
	}
	return view.User.ID, nil
}

// adminProfilesTarget resolves the addressed account, 404 when it does not
// exist; the profile service then finds the profile only in that account's
// store.
func (reg *Registry) adminProfilesTarget(ctx context.Context, rawID ID) (ProfileService, int, *Problem) {
	accounts, p := reg.adminAccounts()
	if p != nil {
		return nil, 0, p
	}
	if reg.deps.Profiles == nil {
		return nil, 0, unavailable("profile")
	}
	id, p := adminAccountID(rawID)
	if p != nil {
		return nil, 0, p
	}
	if _, err := accounts.GetAdminAccount(ctx, id); err != nil {
		return nil, 0, adminAccountError(err)
	}
	return reg.deps.Profiles, id, nil
}

func profileOutputOf(view handlers.ProfileView) (*ProfileOutput, error) {
	profile, p := profileOf(view)
	if p != nil {
		return nil, p
	}
	return &ProfileOutput{Body: profile}, nil
}
