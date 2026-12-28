package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/backup"
)

const (
	// profileImportReadTimeout lets a slow uplink send the largest document:
	// 64 MiB in 5 minutes is about 1.8 Mbit/s. An import holds its upload
	// slot from before its body is read until it ends.
	profileImportReadTimeout = 5 * time.Minute
	// profileImportWriteSlack is the time an import has after its read
	// deadline to wait its turn, commit and answer: the wait plus the
	// listener's whole write timeout, which starts with the request and
	// would otherwise drop the answer to an import that was slow to arrive.
	profileImportWriteSlack = backup.ProfileImportWait + 2*time.Minute
)

// ProfileTransferService exports and imports the signed-in profile's own
// data (docs/architecture/backups.md, "Profile export").
type ProfileTransferService interface {
	Capability() backup.ProfileExportCapability
	Export(ctx context.Context, scope backup.ProfileImportScope) ([]byte, error)
	// Admit takes the account's transfer and an upload slot before an
	// import's body is read, so a server without a free slot refuses it unread.
	Admit(ctx context.Context, userID int) (context.Context, func(), error)
	Import(ctx context.Context, scope backup.ProfileImportScope, data []byte) (*backup.ProfileImportResult, error)
}

// ProfileExportDocument is a silo-profile-export document. Its shape is the
// file format, versioned on its own (docs/architecture/backups.md), not
// this contract, so the schema leaves it open. It is carried as the
// encoded document: an export is written as backup produced it, and an
// import is parsed by backup from the raw body, so neither is decoded here.
//
//nolint:recvcheck // Huma marshals the Body value, so MarshalJSON needs a value receiver; UnmarshalJSON needs a pointer.
type ProfileExportDocument json.RawMessage

// MarshalJSON writes the document as it is.
func (d ProfileExportDocument) MarshalJSON() ([]byte, error) {
	if len(d) == 0 {
		return []byte("null"), nil
	}
	return d, nil
}

// UnmarshalJSON keeps nothing: the import reads the raw body.
func (d *ProfileExportDocument) UnmarshalJSON([]byte) error { return nil }

func (ProfileExportDocument) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: true, Extensions: map[string]any{extExtensionBag: "profile-export-document"},
		Description: "A silo-profile-export document: format, version, server_id, exported_at, profile_name, data (by data type), and items. It never holds account fields, password or PIN hashes, access fields, or allowed libraries."}
}

// ProfileExportCapability describes profile export and import.
type ProfileExportCapability struct {
	Capability
	Format         string   `json:"format" doc:"The document format exports carry and imports accept" example:"silo-profile-export"`
	Version        int      `json:"version" doc:"The newest format version this server writes and reads" example:"2"`
	MaxImportBytes int      `json:"max_import_bytes" doc:"The largest document an import accepts"`
	DataTypes      []string `json:"data_types" doc:"The data types an export carries, in import order"`
}

type ProfileExportCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         ProfileExportCapability
}

type ProfileExportOutput struct {
	ContentDisposition string `header:"Content-Disposition"`
	Body               ProfileExportDocument
}

type ProfileImportInput struct {
	Body    ProfileExportDocument
	RawBody []byte
}

// ProfileImportData is what merging one data type did.
type ProfileImportData struct {
	Type      string   `json:"type" enum:"watch_history,ratings,favorites,collections,dismissals,preferences,notifications"`
	Added     int      `json:"added"`
	Updated   int      `json:"updated"`
	Unchanged int      `json:"unchanged"`
	LeftOut   int      `json:"left_out" doc:"Entries left out: items not in this catalog or that the profile cannot see, or references with nothing to map to"`
	Notes     []string `json:"notes"`
}

// ProfileImportResult reports an import.
type ProfileImportResult struct {
	SameServer bool                `json:"same_server" doc:"The export came from this server; library references were kept only then"`
	Data       []ProfileImportData `json:"data"`
	Unmatched  []string            `json:"unmatched" doc:"Titles of items left out: not in this server's catalog, or not available to this profile. The two are not told apart"`
	Hidden     []string            `json:"hidden" doc:"Always empty: items the profile may not see are listed in unmatched, so an import cannot reveal what a hidden library holds"`
}

type ProfileImportOutput struct{ Body ProfileImportResult }

func registerProfileTransfer(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/profile-export", "getProfileExportCapability", "profiles",
		"Discover profile export and import: the document format and version, the import size limit, and the data types carried.")), grantedCapability),
		func(context.Context, *CapabilityInput) (*ProfileExportCapabilityOutput, error) {
			doc := ProfileExportCapability{Capability: Capability{State: configuredCapabilityState(reg.deps.ProfileTransfer != nil)}, DataTypes: []string{}}
			if svc := reg.deps.ProfileTransfer; svc != nil {
				c := svc.Capability()
				doc.Format, doc.Version, doc.MaxImportBytes, doc.DataTypes = c.Format, c.Version, c.MaxImportBytes, c.DataTypes
			}
			return &ProfileExportCapabilityOutput{Body: doc}, nil
		})

	export := humaOp(http.MethodGet, Prefix+"/profile/export", "exportProfile", "profiles",
		"Download the acting profile's own data as a silo-profile-export document: watch history and progress, ratings, favorites and watchlist, personal collections, dismissals, preferences, and notification preferences, leaving out titles the profile may not see now. It carries no account fields, password or PIN hashes, or access fields.")
	export.Errors = []int{http.StatusForbidden, http.StatusConflict, http.StatusRequestEntityTooLarge}
	Register(reg, withOrigins(viewerOperation(export), grantedRefusedProfileExport), func(ctx context.Context, _ *struct{}) (*ProfileExportOutput, error) {
		svc := reg.deps.ProfileTransfer
		if svc == nil {
			return nil, unavailable("profile export")
		}
		// An export reads the profile's data as the profile may see it now.
		scope, ok := scopeFrom(ctx)
		if !ok || scope.ProfileID == "" || scope.ProfileID != profileFrom(ctx) {
			return nil, NewProblem(TypeProfileVerificationRequired, "Choose a profile to export.")
		}
		data, err := svc.Export(ctx, profileTransferScope(claimsFrom(ctx).UserID, scope))
		if err != nil {
			return nil, profileTransferProblem(err)
		}
		return &ProfileExportOutput{Body: ProfileExportDocument(data), ContentDisposition: mime.FormatMediaType("attachment", map[string]string{dispositionFilenameParam: "silo-profile.json"})}, nil
	})

	imp := humaOp(http.MethodPost, Prefix+"/profile/import", "importProfile", "profiles",
		"Merge a silo-profile-export document into the acting profile: newer progress and history win, ratings, favorites, and dismissals are added where the profile has none, collections gain missing items, and preferences are overwritten. Nothing is deleted, and importing the same document again changes nothing. The target is always the acting profile; a document carrying account or access fields is refused, and items the profile cannot see are left out. A PIN-protected profile needs its PIN-verified session.")
	imp.Errors = []int{http.StatusForbidden, http.StatusConflict}
	imp.BodyReadTimeout = profileImportReadTimeout
	// The service decodes and validates the raw document strictly; a generic
	// decode for the schema check would hold a second copy of a large one.
	imp.SkipValidateBody = true
	// The upload slot is taken before Huma reads the body, so an import
	// the server is too busy for is refused without buffering it.
	imp.Middlewares = huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
		svc, claims := reg.deps.ProfileTransfer, claimsFrom(ctx.Context())
		if svc == nil || claims == nil {
			next(ctx)
			return
		}
		admitted, release, err := svc.Admit(ctx.Context(), claims.UserID)
		if err != nil {
			problem, ok := errors.AsType[*Problem](profileTransferProblem(err))
			if !ok {
				problem = NewProblem(TypeInternalError, "An unexpected error occurred.")
			}
			r, w := humachi.Unwrap(ctx)
			writeProblem(w, r, problem)
			return
		}
		defer release()
		_, w := humachi.Unwrap(ctx)
		// A writer without deadlines (a test recorder) leaves the listener's.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(profileImportReadTimeout + profileImportWriteSlack))
		next(huma.WithContext(ctx, admitted))
	}}
	Register(reg, Operation{Operation: imp, Class: ClassProfileScoped, ServiceBacked: true, DemoRestricted: true,
		RetrySafety: RetrySafetyNaturalIdempotent, MaxBodyBytes: backup.MaxProfileImportBytes, Origins: grantedRefusedHousehold},
		func(ctx context.Context, in *ProfileImportInput) (*ProfileImportOutput, error) {
			svc := reg.deps.ProfileTransfer
			if svc == nil {
				return nil, unavailable("profile import")
			}
			scope, ok := scopeFrom(ctx)
			if !ok || scope.ProfileID == "" || scope.ProfileID != profileFrom(ctx) {
				return nil, NewProblem(TypeProfileVerificationRequired, "Choose a profile to import into.")
			}
			// An exemption from the PIN check (an API key) is not the PIN:
			// a PIN-protected profile's data changes need the verified session.
			if !scope.ProfileVerified || scope.PINVerificationSkipped {
				return nil, NewProblem(TypeProfileVerificationRequired, "Importing into a PIN-protected profile requires entering its PIN.")
			}
			res, err := svc.Import(ctx, profileTransferScope(claimsFrom(ctx).UserID, scope), in.RawBody)
			if err != nil {
				return nil, profileTransferProblem(err)
			}
			out := ProfileImportResult{SameServer: res.SameServer, Data: []ProfileImportData{}, Unmatched: nonNilStrings(res.Unmatched), Hidden: nonNilStrings(res.Hidden)}
			for _, d := range res.Data {
				out.Data = append(out.Data, ProfileImportData{Type: d.Type, Added: d.Added, Updated: d.Updated, Unchanged: d.Unchanged, LeftOut: d.LeftOut, Notes: nonNilStrings(d.Notes)})
			}
			return &ProfileImportOutput{Body: out}, nil
		})
}

func profileTransferProblem(err error) error {
	switch {
	case errors.Is(err, backup.ErrProfileNotFound):
		return NewProblem(TypeNotFound, "Profile not found.")
	case errors.Is(err, backup.ErrProfileImportAccessFields), errors.Is(err, backup.ErrProfileExportTooNew):
		return NewProblem(TypeValidationFailed, err.Error())
	case errors.Is(err, backup.ErrProfileImportTooLarge):
		return NewProblem(TypePayloadTooLarge, err.Error())
	case errors.Is(err, backup.ErrProfileExportTooLarge):
		return NewProblem(TypePayloadTooLarge, err.Error())
	case errors.Is(err, backup.ErrProfileTransferBusy):
		return NewProblem(TypeConflict, "The server is busy with other profile exports and imports. Try again shortly.")
	case errors.Is(err, backup.ErrAccountTransferBusy):
		return NewProblem(TypeConflict, "Another profile export or import for this account is running. Try again when it finishes.")
	}
	if invalid, ok := errors.AsType[*backup.InvalidProfileExportError](err); ok {
		return NewProblem(TypeValidationFailed, invalid.Error())
	}
	return serviceProblem(err)
}

// profileTransferScope is the acting profile and what it may see, for an
// export or an import of its own data.
func profileTransferScope(userID int, scope access.Scope) backup.ProfileImportScope {
	out := backup.ProfileImportScope{
		UserID: userID, ProfileID: scope.ProfileID,
		Maturity: scope.MaturityLimits, DisabledLibraryIDs: scope.DisabledLibraryIDs,
	}
	if scope.LibrariesRestricted {
		out.AllowedLibraryIDs = append([]int{}, scope.AllowedLibraryIDs...)
		out.HiddenLibraryIDs = scope.HiddenLibraryIDs
	}
	return out
}
