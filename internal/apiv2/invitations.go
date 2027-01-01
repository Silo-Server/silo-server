package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/invitations"
	"github.com/Silo-Server/silo-server/internal/models"
)

const listAdminInvitationsOperation = "listAdminInvitations"

// invitationDeliveryUnknown reports an invitation created before delivery was recorded.
const invitationDeliveryUnknown = "unknown"

// InvitationService uses the same transactional lifecycle as legacy handlers.
type InvitationService interface {
	SupportsDefaultProfile() bool
	EmailDeliveryAvailable(context.Context) bool
	Lookup(context.Context, string) (*invitations.LookupResult, error)
	AcceptInvitation(ctx context.Context, token, email, password, device, ip string) (handlers.InvitationAcceptanceView, error)
	GetByID(context.Context, int64) (*models.Invitation, error)
	ListPage(context.Context, *invitations.PageKey, int) ([]*models.Invitation, bool, error)
	Send(context.Context, invitations.SendInput) (*invitations.SendResult, error)
	Resend(context.Context, int64, int64, invitations.Delivery) (*invitations.SendResult, error)
	Revoke(context.Context, int64) error
	// IssueAppCode starts a join through the Silo app
	// (createInvitationAppCode).
	IssueAppCode(context.Context, invitations.AppCodeRequest) (auth.IssuedAppCode, error)
}

type InvitationCapabilities struct {
	Capability
	DefaultProfile bool `json:"default_profile" doc:"Whether the selected profile store can atomically provision a requested default profile."`
	Profileless    bool `json:"profileless"`
	TokenInBody    bool `json:"token_in_body" required:"false" doc:"Whether lookupInvitationLink and acceptInvitationLink, which take the token in the request body, are available. Servers that predate them omit this; read an absent value as false and use the deprecated path operations there."`
}
type InvitationCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         InvitationCapabilities
}
type AdminInvitationCapabilities struct {
	InvitationCapabilities
	EmailDelivery bool `json:"email_delivery" doc:"Whether email is configured, so an invitation can be created with delivery=email."`
}
type AdminInvitationCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminInvitationCapabilities
}
type InvitationTokenInput struct {
	Token string `path:"token" minLength:"1" maxLength:"128"`
}
type InvitationAcceptInput struct {
	SignInDeviceHeaders
	Token     string `path:"token" minLength:"1" maxLength:"128"`
	UserAgent string `header:"User-Agent"`
	Body      struct {
		Email    string `json:"email,omitempty" maxLength:"254" doc:"The invitee's address. Required when the lookup reports email_required; ignored otherwise."`
		Password string `json:"password" minLength:"8" maxLength:"72"`
	}
}

// InvitationLinkInput names an invitation by its claim token in the body. A
// URL would leave the token in the access logs of anything in front of the
// server.
type InvitationLinkInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"128" doc:"The token from the invitation link's fragment"`
	}
}
type InvitationLinkAcceptInput struct {
	SignInDeviceHeaders
	UserAgent string `header:"User-Agent"`
	Body      struct {
		Token    string `json:"token" minLength:"1" maxLength:"128" doc:"The token from the invitation link's fragment"`
		Email    string `json:"email,omitempty" maxLength:"254" doc:"The invitee's address. Required when the lookup reports email_required; ignored otherwise."`
		Password string `json:"password" minLength:"8" maxLength:"72"`
	}
}
type InvitationLookup struct {
	Email               string  `json:"email" doc:"The address the invitation is bound to; empty when email_required is true."`
	EmailRequired       bool    `json:"email_required" doc:"True when the invitation is bound to no address, as for one created with delivery=link: the invitee enters their address at accept."`
	Note                string  `json:"note" doc:"The inviter's note; empty when none."`
	InviterName         string  `json:"inviter_name"`
	ServerName          string  `json:"server_name"`
	ExpiresAt           Instant `json:"expires_at"`
	ShowTour            bool    `json:"show_tour"`
	AcceptanceAvailable bool    `json:"acceptance_available"`
	PasswordJoin        bool    `json:"password_join" doc:"Whether the invitation can be claimed with a password here (acceptInvitationLink): false while the server has local password sign-in off."`
	AppJoin             bool    `json:"app_join" doc:"Whether the invitation can be claimed through the Silo app here (createInvitationAppCode). Requires new enrollment, app key sign-in, local password sign-in and acceptance_available."`
}
type InvitationLookupOutput struct{ Body InvitationLookup }

// InvitationAcceptance always means the account and invitation committed. A
// sign-in-required result must never cause a caller to replay acceptance.
type InvitationAcceptance struct {
	Status      string     `json:"status" enum:"accepted"`
	LoginStatus string     `json:"login_status" enum:"signed_in,sign_in_required"`
	Username    string     `json:"username"`
	Tokens      *TokenPair `json:"tokens,omitempty"`
}
type InvitationAcceptOutput struct{ Body InvitationAcceptance }
type AdminInvitation struct {
	ID             ID       `json:"id"`
	Email          string   `json:"email" doc:"The bound address. Empty for a pending invitation created with delivery=link; after its acceptance, the address the account took."`
	Delivery       string   `json:"delivery" enum:"link,email_sent,email_unconfirmed,unknown" doc:"How the link reached the invitee. email_unconfirmed: the send failed or its outcome is uncertain. unknown: created before delivery was recorded."`
	Role           string   `json:"role" enum:"user,admin"`
	AccessGroupID  *ID      `json:"access_group_id,omitempty"`
	LibraryIDs     []ID     `json:"library_ids" nullable:"true" doc:"Null inherits library access; an empty array is an explicit empty override."`
	CreateProfile  bool     `json:"create_profile"`
	ShowTour       bool     `json:"show_tour"`
	Note           string   `json:"note"`
	InvitedBy      ID       `json:"invited_by"`
	InvitedByName  string   `json:"invited_by_name"`
	Status         string   `json:"status" enum:"pending,accepted,revoked,expired"`
	ExpiresAt      Instant  `json:"expires_at"`
	AcceptedAt     *Instant `json:"accepted_at,omitempty"`
	AcceptedUserID *ID      `json:"accepted_user_id,omitempty"`
	CreatedAt      Instant  `json:"created_at"`
}
type AdminInvitationOutput struct{ Body AdminInvitation }
type AdminInvitationListOutput struct{ Body Collection[AdminInvitation] }
type AdminInvitationIDInput struct {
	ID ID `path:"id" pattern:"^[1-9][0-9]*$"`
}
type AdminInvitationResend struct {
	Delivery string `json:"delivery,omitempty" enum:"link,email" doc:"link: replace the link and email nothing; the invitation keeps its address. email: email the new link; fails when email is not configured or the invitation has no address. Omitted: email when the invitation has an address and email is configured, otherwise return the link for manual delivery."`
}
type AdminInvitationResendInput struct {
	ID   ID                     `path:"id" pattern:"^[1-9][0-9]*$"`
	Body *AdminInvitationResend `required:"false" doc:"Absent resends as delivery is omitted."`
}
type AdminInvitationCreateInput struct {
	RawBody []byte
	Body    struct {
		Email         string `json:"email,omitempty" maxLength:"254" doc:"Required unless delivery is link, which forbids it."`
		Delivery      string `json:"delivery,omitempty" enum:"link,email" doc:"link: create a link to share, with no address and no email. email: email the link; fails when email is not configured. Omitted: email when configured, otherwise return the link for manual delivery."`
		Role          string `json:"role,omitempty" enum:"user,admin" default:"user"`
		AccessGroupID *ID    `json:"access_group_id,omitempty" pattern:"^[1-9][0-9]*$"`
		LibraryIDs    []ID   `json:"library_ids,omitempty" doc:"Omit for inherited access; send [] for an explicit empty override."`
		CreateProfile *bool  `json:"create_profile,omitempty" default:"true"`
		ShowTour      *bool  `json:"show_tour,omitempty" default:"true"`
		Note          string `json:"note,omitempty" maxLength:"4096"`
	}
}
type InvitationDelivery struct {
	Invitation     AdminInvitation `json:"invitation"`
	ClaimURL       string          `json:"claim_url" format:"uri" doc:"One-time disclosure; never retained for replay. Contains the bearer claim token as the URL's fragment, which browsers never send to the server."`
	DeliveryStatus string          `json:"delivery_status" enum:"sent,not_configured,failed_or_unknown,not_requested" doc:"not_requested: a link invitation; nothing was emailed."`
}
type InvitationDeliveryOutput struct {
	Location string `header:"Location"`
	Body     InvitationDelivery
}

func invitationOf(inv *models.Invitation) AdminInvitation {
	delivery := inv.Delivery
	if delivery == "" {
		delivery = invitationDeliveryUnknown
	}
	out := AdminInvitation{ID: IDFromInt(inv.ID), Email: inv.Email, Delivery: delivery, Role: roleOf(inv.Role), CreateProfile: inv.CreateProfile, ShowTour: inv.ShowTour, Note: inv.Note, InvitedBy: IDFromInt(inv.InvitedBy), InvitedByName: inv.InvitedByName, Status: inv.Status(time.Now()), ExpiresAt: NewInstant(inv.ExpiresAt), CreatedAt: NewInstant(inv.CreatedAt)}
	if inv.LibraryIDs != nil {
		out.LibraryIDs = make([]ID, 0, len(inv.LibraryIDs))
		for _, id := range inv.LibraryIDs {
			out.LibraryIDs = append(out.LibraryIDs, IDFromInt(int64(id)))
		}
	}
	if inv.AccessGroupID != nil {
		out.AccessGroupID = new(IDFromInt(*inv.AccessGroupID))
	}
	if inv.AcceptedUserID != nil {
		out.AcceptedUserID = new(IDFromInt(*inv.AcceptedUserID))
	}
	if inv.AcceptedAt != nil {
		out.AcceptedAt = new(NewInstant(*inv.AcceptedAt))
	}
	return out
}
func invitationProblem(err error, public bool) *Problem {
	if p := freshStepProblem(err); p != nil {
		return p
	}
	if p, ok := passwordRuleProblem(err, "password"); ok && public {
		return p
	}
	switch {
	case errors.Is(err, invitations.ErrNotFound):
		return NewProblem(TypeNotFound, "Invitation not found or no longer available.")
	case errors.Is(err, invitations.ErrNotClaimable):
		if public {
			return NewProblem(TypeNotFound, "Invitation not found or no longer available.")
		}
		return NewProblem(TypeConflict, "The invitation changed; reload before continuing.")
	case errors.Is(err, invitations.ErrEmailTaken):
		return NewProblem(TypeConflict, "An account already uses this email or username.")
	case public && (errors.Is(err, invitations.ErrInvalidEmail) || errors.Is(err, invitations.ErrEmailRequired)):
		// Only a link invitation's accept takes an address from the caller.
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + ".email", Code: codeInvalid, Detail: "Enter a valid email address, like name@example.com."})
	case errors.Is(err, invitations.ErrInvalidEmail), errors.Is(err, invitations.ErrAdminGrouped):
		return NewProblem(TypeValidationFailed, "Invalid invitation configuration.")
	case errors.Is(err, access.ErrGroupNotFound):
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + ".access_group_id", Code: codeInvalid, Detail: "Access group does not exist."})
	case errors.Is(err, invitations.ErrRoleNotAllowed):
		return NewProblem(TypePermissionDenied, "The requested role is not allowed.")
	case errors.Is(err, auth.ErrLocalLoginDisabled):
		return NewProblem(TypeLocalLoginDisabled, "Password sign-in is turned off on this server, so invitations can't be sent or claimed. Turn it back on in Settings → Sign-in, or let people sign in with the server's sign-in provider.")
	case errors.Is(err, auth.ErrTransactionalProfileUnavailable):
		return NewProblem(TypeCapabilityUnsupported, "The selected store cannot atomically create the required profile.")
	case errors.Is(err, invitations.ErrNoAddress):
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + ".delivery", Code: codeInvalid, Detail: "A link invitation has no email address to send to."})
	case errors.Is(err, invitations.ErrEmailUnavailable):
		return NewProblem(TypeCapabilityNotConfigured, "Email is not configured; create a link instead.")
	case errors.Is(err, invitations.ErrNoLinkBase):
		return NewProblem(TypeCapabilityNotConfigured, "Invitation links are not configured.")
	case errors.Is(err, passwordhash.ErrBusy):
		return passwordHashBusyProblem()
	default:
		return NewProblem(TypeInternalError, "Unable to process invitation.")
	}
}
func (reg *Registry) invitationService() (InvitationService, *Problem) {
	if reg.deps.Invitations == nil {
		return nil, CapabilityProblem(StateNotConfigured, "invitations")
	}
	return reg.deps.Invitations, nil
}
func invitationID(id ID) (int64, *Problem) {
	n, p := id.positive64("path.id")
	if p != nil {
		return 0, NewProblem(TypeValidationFailed, "Invalid invitation ID.")
	}
	return n, nil
}
func invitationDelivery(result *invitations.SendResult, err error) (*InvitationDeliveryOutput, error) {
	if result == nil {
		return nil, invitationProblem(err, false)
	}
	status := StateNotConfigured
	if result.Delivery == invitations.DeliveryLink {
		status = "not_requested"
	} else if err != nil {
		status = "failed_or_unknown"
	} else if result.EmailSent {
		status = "sent"
	}
	return &InvitationDeliveryOutput{Location: Prefix + "/admin/invitations/" + strconv.FormatInt(result.Invitation.ID, 10), Body: InvitationDelivery{Invitation: invitationOf(result.Invitation), ClaimURL: result.ClaimURL, DeliveryStatus: status}}, nil
}
func registerInvitations(reg *Registry) {
	op := func(method, path, id string, public bool) Operation {
		o := Operation{Operation: humaOp(method, Prefix+path, id, "invitations", "Manage emailed invitations."), Class: ClassActingAdmin, ServiceBacked: true, DemoRestricted: isMutatingMethod(method)}
		o.Errors = []int{http.StatusConflict, http.StatusTooManyRequests}
		if public {
			o.Class = ClassPublic
			o.DemoRestricted = false
			o.RateLimitBucket = "invitation"
		}
		if method == http.MethodPost {
			o.Errors = append(o.Errors, http.StatusNotImplemented)
			o.RetrySafety = RetrySafetyNonRetryable
		}
		if method == http.MethodDelete {
			o.RetrySafety = RetrySafetyNaturalIdempotent
		}
		return o
	}
	capabilities := func(_ context.Context, _ *CapabilityInput) (*InvitationCapabilitiesOutput, error) {
		state := StateNotConfigured
		profile, profileless := false, false
		if reg.deps.Invitations != nil {
			state = StateAvailable
			profile = reg.deps.Invitations.SupportsDefaultProfile()
			profileless = true
		}
		return &InvitationCapabilitiesOutput{Body: InvitationCapabilities{Capability: Capability{State: state}, DefaultProfile: profile, Profileless: profileless, TokenInBody: true}}, nil
	}
	Register(reg, op(http.MethodGet, "/invitations/capabilities", "getInvitationCapabilities", true), capabilities)
	Register(reg, op(http.MethodGet, "/admin/invitations/capabilities", "getAdminInvitationCapabilities", false), func(ctx context.Context, in *CapabilityInput) (*AdminInvitationCapabilitiesOutput, error) {
		base, err := capabilities(ctx, in)
		if err != nil {
			return nil, err
		}
		out := &AdminInvitationCapabilitiesOutput{Status: base.Status, ETag: base.ETag, CacheControl: base.CacheControl, Body: AdminInvitationCapabilities{InvitationCapabilities: base.Body}}
		if reg.deps.Invitations != nil {
			out.Body.EmailDelivery = reg.deps.Invitations.EmailDeliveryAvailable(ctx)
		}
		return out, nil
	})
	lookup := func(ctx context.Context, token string) (*InvitationLookupOutput, error) {
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		view, err := svc.Lookup(ctx, token)
		if err != nil {
			return nil, invitationProblem(err, true)
		}
		acceptance := !view.CreateProfile || svc.SupportsDefaultProfile()
		appJoin := false
		if keys := reg.deps.AppKeys; keys != nil && keys.AppKeyEnrollmentEnabled() && view.LocalPasswords && acceptance {
			if appJoin, err = reg.appKeySwitch(ctx, keys); err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &InvitationLookupOutput{Body: InvitationLookup{Email: view.Email, EmailRequired: view.EmailRequired, Note: view.Note, InviterName: view.InviterName, ServerName: view.ServerName, ExpiresAt: NewInstant(view.ExpiresAt), ShowTour: view.ShowTour, AcceptanceAvailable: acceptance,
			PasswordJoin: view.LocalPasswords, AppJoin: appJoin}}, nil
	}
	accept := func(ctx context.Context, token, email, password, userAgent string) (*InvitationAcceptOutput, error) {
		// The byte limit holds under every policy; the schema's maxLength
		// counts characters. Refused at the member, in the policy's words.
		if err := (auth.PasswordPolicy{}).Check(password); errors.Is(err, auth.ErrPasswordTooLong) {
			p, _ := passwordRuleProblem(err, "password")
			return nil, p
		}
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		view, err := svc.AcceptInvitation(withClientDevice(ctx), token, email, password, userAgent, clientip.FromContext(ctx))
		if err != nil && !errors.Is(err, invitations.ErrSessionStart) {
			return nil, invitationProblem(err, true)
		}
		out := InvitationAcceptance{Status: models.InvitationStatusAccepted, LoginStatus: "sign_in_required", Username: view.Username}
		if view.Tokens != nil && err == nil {
			out.LoginStatus = "signed_in"
			out.Tokens = new(tokenPairFromView(*view.Tokens))
		}
		return &InvitationAcceptOutput{Body: out}, nil
	}
	acceptOp := func(path, id string) Operation {
		o := op(http.MethodPost, path, id, true)
		o.DefaultStatus = http.StatusCreated
		// An invitation creates a local-password account: while the server
		// turns local password sign-in off it is refused, unspent, with 403
		// local_login_disabled.
		o.Errors = append(o.Errors, http.StatusForbidden)
		return o
	}

	// The claim screen sends the invitation's token in the body. An unknown,
	// used, revoked, or expired invitation is 404; the path forms get that
	// from the path parameter, so the body forms declare it.
	lookupLink := op(http.MethodPost, "/invitations/lookup", "lookupInvitationLink", true)
	lookupLink.Summary = "Describe an invitation link for the claim screen."
	// A read sent as POST to keep the token out of the URL.
	lookupLink.RetrySafety = RetrySafetyNaturalIdempotent
	lookupLink.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests}
	Register(reg, lookupLink, func(ctx context.Context, in *InvitationLinkInput) (*InvitationLookupOutput, error) {
		return lookup(ctx, in.Body.Token)
	})
	acceptLink := acceptOp("/invitations/accept", "acceptInvitationLink")
	acceptLink.Summary = "Create the invited account through an invitation link."
	acceptLink.Errors = append(acceptLink.Errors, http.StatusNotFound)
	Register(reg, acceptLink, func(ctx context.Context, in *InvitationLinkAcceptInput) (*InvitationAcceptOutput, error) {
		return accept(ctx, in.Body.Token, in.Body.Email, in.Body.Password, in.UserAgent)
	})

	// The path forms stay for callers that predate the body forms; released
	// Android builds claim invitations through them.
	lookupPath := op(http.MethodGet, "/invitations/{token}", "lookupInvitation", true)
	lookupPath.Description = "Deprecated: a token in the path reaches the access logs of anything in front of the server. Use lookupInvitationLink."
	lookupPath.Deprecation = linkTokenPathDeprecation
	Register(reg, lookupPath, func(ctx context.Context, in *InvitationTokenInput) (*InvitationLookupOutput, error) {
		return lookup(ctx, in.Token)
	})
	acceptPath := acceptOp("/invitations/{token}/accept", "acceptInvitation")
	acceptPath.Description = "Deprecated: a token in the path reaches the access logs of anything in front of the server. Use acceptInvitationLink."
	acceptPath.Deprecation = linkTokenPathDeprecation
	Register(reg, acceptPath, func(ctx context.Context, in *InvitationAcceptInput) (*InvitationAcceptOutput, error) {
		return accept(ctx, in.Token, in.Body.Email, in.Body.Password, in.UserAgent)
	})
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, op(http.MethodGet, "/admin/invitations", listAdminInvitationsOperation, false), func(ctx context.Context, in *CursorListInput) (*AdminInvitationListOutput, error) {
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		scope := CursorScope{OperationID: listAdminInvitationsOperation, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx), Filter: "v1/limit=" + strconv.Itoa(in.Limit), Sort: "created_at:desc", Tiebreaker: "id:desc"}
		var after *invitations.PageKey
		if in.Cursor != "" {
			after = new(invitations.PageKey)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
			if after.ID <= 0 || after.CreatedAt.IsZero() {
				return nil, NewProblem(TypeInvalidCursor, "Invalid invitation cursor.")
			}
		}
		rows, more, err := svc.ListPage(ctx, after, in.Limit)
		if err != nil {
			return nil, invitationProblem(err, false)
		}
		items := make([]AdminInvitation, 0, len(rows))
		for _, row := range rows {
			items = append(items, invitationOf(row))
		}
		next := ""
		if more {
			if len(rows) == 0 {
				return nil, NewProblem(TypeInternalError, "Unable to page invitations.")
			}
			last := rows[len(rows)-1]
			next, err = cursors.Encode(scope, invitations.PageKey{CreatedAt: last.CreatedAt, ID: last.ID})
			if err != nil {
				return nil, NewProblem(TypeInternalError, "Unable to encode cursor.")
			}
		}
		return &AdminInvitationListOutput{Body: Paginated(items, next)}, nil
	})
	Register(reg, op(http.MethodGet, "/admin/invitations/{id}", "getAdminInvitation", false), func(ctx context.Context, in *AdminInvitationIDInput) (*AdminInvitationOutput, error) {
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		id, p := invitationID(in.ID)
		if p != nil {
			return nil, p
		}
		row, err := svc.GetByID(ctx, id)
		if err != nil {
			return nil, invitationProblem(err, false)
		}
		return &AdminInvitationOutput{Body: invitationOf(row)}, nil
	})
	create := op(http.MethodPost, "/admin/invitations", "createAdminInvitation", false)
	create.Description = "Creates an invitation. An administrator with two-step sign-in needs a recent second step (403 recent_second_factor_required, see verifySecondFactor) to invite an administrator; any other invitation needs none. An API key of such an administrator cannot do it (403 permission_denied)."
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, func(ctx context.Context, in *AdminInvitationCreateInput) (*InvitationDeliveryOutput, error) {
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		createProfile := in.Body.CreateProfile == nil || *in.Body.CreateProfile
		showTour := in.Body.ShowTour == nil || *in.Body.ShowTour
		if createProfile && !svc.SupportsDefaultProfile() {
			return nil, invitationProblem(auth.ErrTransactionalProfileUnavailable, false)
		}
		delivery := invitations.Delivery(in.Body.Delivery)
		if delivery == invitations.DeliveryLink {
			if in.Body.Email != "" {
				return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
					WithErrors(ProblemError{Location: locationBody + ".email", Code: codeInvalid, Detail: "A link invitation has no email address; the invitee enters one."})
			}
		} else if p := invalidEmailProblem(in.Body.Email); p != nil {
			return nil, p
		}
		input := invitations.SendInput{Email: in.Body.Email, Delivery: delivery, Role: in.Body.Role, CreateProfile: createProfile, ShowTour: showTour, Note: in.Body.Note, InvitedBy: int64(claimsFrom(ctx).UserID)}
		if in.Body.AccessGroupID != nil {
			id, p := invitationID(*in.Body.AccessGroupID)
			if p != nil {
				return nil, p
			}
			input.AccessGroupID = &id
		}
		if in.Body.LibraryIDs != nil {
			input.LibraryIDs = make([]int, 0, len(in.Body.LibraryIDs))
			for _, id := range in.Body.LibraryIDs {
				n, p := id.positive("body.library_ids")
				if p != nil {
					return nil, NewProblem(TypeValidationFailed, "Invalid library ID.")
				}
				input.LibraryIDs = append(input.LibraryIDs, n)
			}
			if p := reg.rejectUnknownLibraries(ctx, &input.LibraryIDs, locationLibraryIDs); p != nil {
				return nil, p
			}
		}
		return invitationDelivery(svc.Send(ctx, input))
	})
	resend := op(http.MethodPost, "/admin/invitations/{id}/resend", "resendAdminInvitation", false)
	resend.Description = "Replaces an invitation with a new one. An administrator with two-step sign-in needs a recent second step (403 recent_second_factor_required, see verifySecondFactor) when the invitation is for an administrator; any other needs none. An API key of such an administrator cannot do it (403 permission_denied)."
	resend.DefaultStatus = http.StatusCreated
	Register(reg, resend, func(ctx context.Context, in *AdminInvitationResendInput) (*InvitationDeliveryOutput, error) {
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		id, p := invitationID(in.ID)
		if p != nil {
			return nil, p
		}
		prior, err := svc.GetByID(ctx, id)
		if err != nil {
			return nil, invitationProblem(err, false)
		}
		if prior.CreateProfile && !svc.SupportsDefaultProfile() {
			return nil, invitationProblem(auth.ErrTransactionalProfileUnavailable, false)
		}
		delivery := invitations.DeliveryDefault
		if in.Body != nil {
			delivery = invitations.Delivery(in.Body.Delivery)
		}
		return invitationDelivery(svc.Resend(ctx, id, int64(claimsFrom(ctx).UserID), delivery))
	})
	revoke := op(http.MethodDelete, "/admin/invitations/{id}", "revokeAdminInvitation", false)
	revoke.DefaultStatus = http.StatusNoContent
	Register(reg, revoke, func(ctx context.Context, in *AdminInvitationIDInput) (*struct{}, error) {
		svc, p := reg.invitationService()
		if p != nil {
			return nil, p
		}
		id, p := invitationID(in.ID)
		if p != nil {
			return nil, p
		}
		if err := svc.Revoke(ctx, id); err != nil {
			return nil, invitationProblem(err, false)
		}
		return &struct{}{}, nil
	})
}
