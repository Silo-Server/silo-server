package middleware

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/policy"
)

const (
	siloDeviceIDHeader                 = "X-Silo-Device-Id"
	policyInternalErrorCode            = "internal_error"
	activeProfileVerificationFailedMsg = "Failed to verify active profile"
	metadataCurationRequiredMsg        = "Metadata curation permission required"
	markerEditRequiredMsg              = "Marker editing permission required"
	itemIDRequiredMsg                  = "Item ID is required"
)

// PermissionDecider is the narrow policy decision interface used by route
// gates. *policy.PDP satisfies it.
type PermissionDecider interface {
	CheckPermission(context.Context, policy.PermissionInput) (policy.PermissionDecision, policy.Meta, error)
}

// NewPolicyActingAdminDecider is the acting-admin decision evaluated by the
// policy PDP, the one production wires into both the admin route gate and
// ProvideActingAdmin.
func NewPolicyActingAdminDecider(pdp PermissionDecider, primaryChecker PrimaryProfileChecker, household HouseholdProfileRequirement) ActingAdminDecider {
	return func(ctx context.Context, in ActingAdminRequest) (bool, error) {
		facts, err := resolveActingAdminFactsFor(ctx, in.Claims, in.ProfileID, primaryChecker, household)
		if err != nil {
			return false, err
		}
		if pdp == nil {
			return false, errMissingPolicyDecider{}
		}
		decision, _, err := pdp.CheckPermission(ctx, policy.PermissionInput{
			SchemaVersion:            1,
			UserID:                   in.Claims.UserID,
			Role:                     in.Claims.Role,
			UserEnabled:              true,
			Permission:               policy.PermissionActingAdmin,
			DeclaredProfileID:        facts.declaredProfileID,
			ActingAsPrimary:          facts.actingAsPrimary,
			HouseholdRequiresProfile: facts.householdRequiresProfile,
			RequestTime:              policyRequestTime(),
			DeviceID:                 in.DeviceID,
			ClientIP:                 clientip.FromContext(ctx),
		})
		if err != nil {
			return false, err
		}
		return decision.Allowed, nil
	}
}

// NewPolicyManagementAccess answers whether the current request would pass the
// gates in front of policy management, viewer access and then acting admin, with
// a policy that is not running yet. The request has already passed both, so its
// profile's PIN is not asked for again.
func NewPolicyManagementAccess(resolver *policy.ViewerResolver, primaryChecker PrimaryProfileChecker, household HouseholdProfileRequirement) policy.ManagementAccess {
	return func(ctx context.Context, pdp *policy.PDP) (bool, error) {
		claims := GetClaims(ctx)
		if claims == nil || claims.Role != models.RoleAdmin {
			return false, nil
		}
		in := ActingAdminRequest{Claims: claims, ProfileID: GetProfileID(ctx)}
		if source, _ := ctx.Value(actingAdminContextKey{}).(*actingAdminSource); source != nil {
			in.DeviceID = source.deviceID
		}
		_, err := resolver.WithPDP(pdp).Resolve(ctx, access.ResolveInput{
			UserID:              claims.UserID,
			SessionID:           claims.SessionID,
			ProfileID:           in.ProfileID,
			SkipPINVerification: true,
		})
		if errors.Is(err, access.ErrProfileUnverified) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return NewPolicyActingAdminDecider(pdp, primaryChecker, household)(ctx, in)
	}
}

// PolicyPermissionMiddleware mirrors PermissionMiddleware with authorization
// decisions evaluated by the policy PDP.
type PolicyPermissionMiddleware struct {
	users        PermissionUserLoader
	libraries    MetadataTargetLibraryResolver
	checkPrimary PrimaryProfileChecker
	household    HouseholdProfileRequirement
	pdp          PermissionDecider
	groups       access.GroupPolicyProvider
}

// NewPolicyPermissionMiddleware creates a PDP-backed permission middleware.
func NewPolicyPermissionMiddleware(
	users PermissionUserLoader,
	libraries MetadataTargetLibraryResolver,
	checkPrimary PrimaryProfileChecker,
	household HouseholdProfileRequirement,
	pdp PermissionDecider,
	groups ...access.GroupPolicyProvider,
) *PolicyPermissionMiddleware {
	var groupProvider access.GroupPolicyProvider
	if len(groups) > 0 {
		groupProvider = groups[0]
	}
	return &PolicyPermissionMiddleware{
		users:        users,
		libraries:    libraries,
		checkPrimary: checkPrimary,
		household:    household,
		pdp:          pdp,
		groups:       groupProvider,
	}
}

// RequireMetadataCurationForItem allows acting admins or users with
// metadata_curation permission when every library containing the target item is
// within the user's assigned libraries. It preserves the legacy middleware's
// lookup ordering and outward error mapping.
func (m *PolicyPermissionMiddleware) RequireMetadataCurationForItem(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		curator, ok := m.authorizeCurator(w, r, true)
		if !ok {
			return
		}
		if curator.actingAdmin {
			next.ServeHTTP(w, r.WithContext(access.WithMetadataCurationAuthorizer(r.Context(), func(ctx context.Context, _ []int) error { return ctx.Err() })))
			return
		}
		contentID := chi.URLParam(r, "id")
		user, effective, facts := curator.user, curator.effective, curator.facts
		targetLibraries, err := m.libraries.ResolveMetadataTargetLibraryIDs(r.Context(), contentID)
		if err != nil {
			writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, "Failed to resolve item libraries")
			return
		}
		if len(targetLibraries) == 0 {
			writePermissionError(w, http.StatusNotFound, "not_found", "Item not found")
			return
		}

		input := policy.PermissionInput{
			UserID:                   user.ID,
			Role:                     user.Role,
			UserEnabled:              user.Enabled,
			AssignedPermissions:      slices.Clone(effective.Permissions),
			Permission:               policy.PermissionMetadataCuration,
			DeclaredProfileID:        facts.declaredProfileID,
			ActingAsPrimary:          facts.actingAsPrimary,
			HouseholdRequiresProfile: facts.householdRequiresProfile,
			TargetLibraryIDs:         slices.Clone(targetLibraries),
			UserLibraryIDs:           slices.Clone(effective.LibraryIDs),
			UserLibrariesRestricted:  effective.LibraryIDs != nil,
		}
		decision, err := m.checkPermission(r, input)
		if err != nil {
			writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, "Failed to verify metadata curation permission")
			return
		}
		if !decision.Allowed {
			if decision.ReasonCode == policy.ReasonCodeItemOutsideUserLibraries {
				writeForbidden(w, "Item is outside your assigned libraries")
				return
			}
			writeForbidden(w, metadataCurationRequiredMsg)
			return
		}

		input.SchemaVersion = 1
		input.DeviceID = policyDeviceID(r)
		input.ClientIP = clientip.FromContext(r.Context())
		authorize := func(ctx context.Context, libraries []int) error {
			current := input
			current.TargetLibraryIDs = slices.Clone(libraries)
			current.RequestTime = policyRequestTime()
			decision, _, err := m.pdp.CheckPermission(ctx, current)
			if err != nil {
				return err
			}
			if !decision.Allowed {
				return access.ErrMetadataCurationScope
			}
			return nil
		}
		// Queued work can't reach the PDP inputs of this request (device,
		// client IP, request time), so it is held to the curator's libraries.
		ctx := access.WithMetadataCurationScope(r.Context(), access.MetadataCurationScope{LibraryIDs: slices.Clone(effective.LibraryIDs)})
		next.ServeHTTP(w, r.WithContext(access.WithMetadataCurationAuthorizer(ctx, authorize)))
	})
}

// curatorCheck is what the curation gates learn about the caller: an acting
// admin, or a delegated curator with the given effective policy.
type curatorCheck struct {
	actingAdmin bool
	user        *models.User
	effective   access.EffectiveUserPolicy
	facts       actingAdminFacts
}

// authorizeCurator admits an acting admin or an account holding
// metadata_curation, before any library check. needItem refuses a request
// without an {id} once the admin bypass is ruled out, as the item gate always
// has. A refusal is written to w and ok is false.
func (m *PolicyPermissionMiddleware) authorizeCurator(w http.ResponseWriter, r *http.Request, needItem bool) (curatorCheck, bool) {
	claims := GetClaims(r.Context())
	if claims == nil {
		writeUnauthorized(w, "Authentication required", ReasonAuthenticationRequired)
		return curatorCheck{}, false
	}

	facts, err := m.actingAdminFacts(r, claims)
	if err != nil {
		writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, activeProfileVerificationFailedMsg)
		return curatorCheck{}, false
	}
	if claims.Role == models.RoleAdmin {
		actingAdmin, err := m.checkPermission(r, policy.PermissionInput{
			UserID:                   claims.UserID,
			Role:                     claims.Role,
			UserEnabled:              true,
			Permission:               policy.PermissionActingAdmin,
			DeclaredProfileID:        facts.declaredProfileID,
			ActingAsPrimary:          facts.actingAsPrimary,
			HouseholdRequiresProfile: facts.householdRequiresProfile,
		})
		if err != nil {
			writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, activeProfileVerificationFailedMsg)
			return curatorCheck{}, false
		}
		if actingAdmin.Allowed {
			return curatorCheck{actingAdmin: true}, true
		}
	}
	if m == nil || m.users == nil || m.pdp == nil || needItem && m.libraries == nil {
		writeForbidden(w, metadataCurationRequiredMsg)
		return curatorCheck{}, false
	}

	if needItem && chi.URLParam(r, "id") == "" {
		writePermissionErrorReason(w, http.StatusBadRequest, "bad_request", itemIDRequiredMsg, ReasonItemIDRequired)
		return curatorCheck{}, false
	}

	user, err := m.users.GetByID(r.Context(), claims.UserID)
	if err != nil || user == nil || !user.Enabled {
		writeForbidden(w, metadataCurationRequiredMsg)
		return curatorCheck{}, false
	}
	effective, err := access.EffectivePolicyForUser(r.Context(), user, m.groups)
	if err != nil {
		writeForbidden(w, metadataCurationRequiredMsg)
		return curatorCheck{}, false
	}

	permissionOnlyInput := policy.PermissionInput{
		UserID:                   user.ID,
		Role:                     user.Role,
		UserEnabled:              user.Enabled,
		AssignedPermissions:      slices.Clone(effective.Permissions),
		Permission:               policy.PermissionMetadataCuration,
		DeclaredProfileID:        facts.declaredProfileID,
		ActingAsPrimary:          facts.actingAsPrimary,
		HouseholdRequiresProfile: facts.householdRequiresProfile,
		TargetLibraryIDs:         []int{0},
	}
	permissionOnly, err := m.checkPermission(r, permissionOnlyInput)
	if err != nil {
		writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, "Failed to verify metadata curation permission")
		return curatorCheck{}, false
	}
	if !permissionOnly.Allowed {
		writeForbidden(w, metadataCurationRequiredMsg)
		return curatorCheck{}, false
	}
	return curatorCheck{user: user, effective: effective, facts: facts}, true
}

// RequireMetadataCurationLibraries admits an acting admin or an account
// holding metadata_curation to a request with no single target item, such as
// the Metadata Manager listing. A curator's assigned libraries are recorded as
// the request's MetadataCurationScope; the handler holds its results to them.
// An acting admin carries no scope.
func (m *PolicyPermissionMiddleware) RequireMetadataCurationLibraries(next http.Handler) http.Handler {
	return curationLibrariesGate(m.authorizeCurator, next)
}

// curationLibrariesGate runs a listing behind authorize: an acting admin as
// is, a curator with their assigned libraries recorded as the request's scope.
func curationLibrariesGate(authorize func(http.ResponseWriter, *http.Request, bool) (curatorCheck, bool), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		curator, ok := authorize(w, r, false)
		if !ok {
			return
		}
		if curator.actingAdmin {
			next.ServeHTTP(w, r)
			return
		}
		scope := access.MetadataCurationScope{LibraryIDs: slices.Clone(curator.effective.LibraryIDs)}
		next.ServeHTTP(w, r.WithContext(access.WithMetadataCurationScope(r.Context(), scope)))
	})
}

// RequireMarkerEdit gates manual marker writes through the policy PDP. Unlike
// the legacy handler check, admins are not short-circuited: the decision runs
// through the policy so group masks and custom overrides can tighten it.
func (m *PolicyPermissionMiddleware) RequireMarkerEdit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := GetClaims(r.Context())
		if claims == nil {
			writeUnauthorized(w, "Authentication required", ReasonAuthenticationRequired)
			return
		}
		if m == nil || m.users == nil || m.pdp == nil {
			writeForbidden(w, markerEditRequiredMsg)
			return
		}

		// The admin grant for marker_edit is an acting-admin decision (#1911),
		// so the policy needs the same profile and household facts.
		facts, err := m.actingAdminFacts(r, claims)
		if err != nil {
			writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, activeProfileVerificationFailedMsg)
			return
		}
		user, err := m.users.GetByID(r.Context(), claims.UserID)
		if err != nil || user == nil || !user.Enabled {
			writeForbidden(w, markerEditRequiredMsg)
			return
		}
		effective, err := access.EffectivePolicyForUser(r.Context(), user, m.groups)
		if err != nil {
			writeForbidden(w, markerEditRequiredMsg)
			return
		}

		decision, err := m.checkPermission(r, policy.PermissionInput{
			UserID:                   user.ID,
			Role:                     user.Role,
			UserEnabled:              user.Enabled,
			AssignedPermissions:      slices.Clone(effective.Permissions),
			Permission:               policy.PermissionMarkerEdit,
			DeclaredProfileID:        facts.declaredProfileID,
			ActingAsPrimary:          facts.actingAsPrimary,
			HouseholdRequiresProfile: facts.householdRequiresProfile,
		})
		if err != nil {
			writePermissionError(w, http.StatusInternalServerError, policyInternalErrorCode, "Failed to verify marker edit permission")
			return
		}
		if !decision.Allowed {
			writeForbidden(w, markerEditRequiredMsg)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (m *PolicyPermissionMiddleware) actingAdminFacts(r *http.Request, claims *auth.Claims) (actingAdminFacts, error) {
	if m == nil {
		return resolveActingAdminFacts(r, claims, nil, nil)
	}
	return resolveActingAdminFacts(r, claims, m.checkPrimary, m.household)
}

func (m *PolicyPermissionMiddleware) checkPermission(r *http.Request, input policy.PermissionInput) (policy.PermissionDecision, error) {
	if m == nil || m.pdp == nil {
		return policy.PermissionDecision{}, errMissingPolicyDecider{}
	}
	input.SchemaVersion = 1
	input.RequestTime = policyRequestTime()
	input.DeviceID = policyDeviceID(r)
	input.ClientIP = clientip.FromContext(r.Context())
	decision, _, err := m.pdp.CheckPermission(r.Context(), input)
	return decision, err
}

type errMissingPolicyDecider struct{}

func (errMissingPolicyDecider) Error() string {
	return "missing policy permission decider"
}

// actingAdminFacts are the Go-side lookups the acting-admin policy rule reads:
// Rego never touches the database.
type actingAdminFacts struct {
	declaredProfileID        string
	actingAsPrimary          bool
	householdRequiresProfile bool
}

// resolveActingAdminFacts precomputes the acting-admin inputs. With a declared
// profile it reports whether that profile is the account's primary. Without
// one it reports, for an admin login session, whether the household requires
// a declared profile (profileLessAdminRefused); API keys and non-admins never
// pay that lookup.
func resolveActingAdminFacts(r *http.Request, claims *auth.Claims, checkPrimary PrimaryProfileChecker, household HouseholdProfileRequirement) (actingAdminFacts, error) {
	return resolveActingAdminFactsFor(r.Context(), claims, declaredProfileID(r), checkPrimary, household)
}

func resolveActingAdminFactsFor(ctx context.Context, claims *auth.Claims, profileID string, checkPrimary PrimaryProfileChecker, household HouseholdProfileRequirement) (actingAdminFacts, error) {
	if profileID == "" {
		if claims == nil || claims.Role != models.RoleAdmin {
			return actingAdminFacts{}, nil
		}
		refused, err := profileLessAdminRefused(ctx, claims, household)
		return actingAdminFacts{householdRequiresProfile: refused}, err
	}
	if checkPrimary == nil {
		return actingAdminFacts{declaredProfileID: profileID, actingAsPrimary: true}, nil
	}
	isPrimary, found, err := checkPrimary(ctx, claims.UserID, profileID)
	if err != nil {
		return actingAdminFacts{declaredProfileID: profileID}, err
	}
	return actingAdminFacts{declaredProfileID: profileID, actingAsPrimary: found && isPrimary}, nil
}

func policyRequestTime() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func policyDeviceID(r *http.Request) string {
	return r.Header.Get(siloDeviceIDHeader)
}
