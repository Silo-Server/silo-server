package apiv2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// NodePairingService adds a Mac as a transcode node from one "Add a Mac"
// (nodepairing.Service).
type NodePairingService interface {
	BinaryAvailable() bool
	Mint(ctx context.Context, req nodepairing.MintRequest) (*nodepairing.Minted, error)
	Get(ctx context.Context, id string) (*nodepool.Pairing, error)
	Revoke(ctx context.Context, id string) error
	Redeem(ctx context.Context, in nodepool.RedeemInput) (*nodepool.RedeemResult, error)
	OpenBinary(wantSHA256 string) (*os.File, time.Time, error)
}

// nodePairingCacheControl keeps every pairing answer, which can carry a
// secret or a node key, out of every cache.
const nodePairingCacheControl = "no-store"

// nodePairingBucket is the per-client budget of the two public pairing routes.
const nodePairingBucket = "node_pairing"

var (
	pairingIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	sha256Pattern    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// AdminNodePairingCreate is the "Add a Mac" body.
type AdminNodePairingCreate struct {
	CoreURL    string `json:"core_url" format:"uri" minLength:"1" maxLength:"2048" doc:"The address the Mac uses for this server: an http or https URL, with any path prefix. Prefer a direct local-network or Tailscale address; a reverse proxy works, but the node's media then goes through it."`
	SPKISHA256 string `json:"spki_sha256,omitempty" maxLength:"64" doc:"The local_route.spki_sha256 pin from GET /system/connections, when core_url is a direct address of this server's API port. The Mac then talks to the server over TLS that must present this key, whatever core_url's scheme says."`
	PinnedURL  string `json:"pinned_url,omitempty" format:"uri" maxLength:"2048" doc:"The address the server uses for the Mac, for a custom setup. Absent means the Mac reports its address and the server checks and follows it."`
	Name       string `json:"name" minLength:"1" maxLength:"1024"`
	Group      string `json:"group,omitempty" maxLength:"1024"`
	MaxJobs    *int   `json:"max_jobs,omitempty" minimum:"0" maximum:"2147483647"`
}

// AdminNodePairingCreateInput is the createAdminNodePairing request.
type AdminNodePairingCreateInput struct {
	Body AdminNodePairingCreate
}

// AdminNodePairingCreated is a new pairing, with what is shown only once.
type AdminNodePairingCreated struct {
	AdminNodePairing
	PairingText string `json:"pairing_text" doc:"One line for the Silo Node app, or for silo node install --pair - on standard input. Carries the one-time secret; shown only in this response."`
	Command     string `json:"command" doc:"The Terminal command for the Mac: downloads the node binary, checks it against binary_sha256, and runs its installer with pairing_text on standard input, so the secret is in no process's arguments. Shown only in this response."`
}

// AdminNodePairingCreatedOutput is the createAdminNodePairing response.
type AdminNodePairingCreatedOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AdminNodePairingCreated
}

// AdminNodePairing is a pairing's state, for the dialog that watches it.
type AdminNodePairing struct {
	ID           string     `json:"id"`
	State        string     `json:"state" enum:"pending,redeemed,confirmed,failed,expired,revoked" doc:"pending until the Mac redeems it; redeemed while the server checks the Mac's address; confirmed once the node is reachable, shows VideoToolbox and is enabled; failed with a reason while it can still be retried; expired or revoked when it closed unconfirmed."`
	Name         string     `json:"name"`
	CoreURL      string     `json:"core_url" format:"uri"`
	AddressMode  string     `json:"address_mode" enum:"automatic,pinned"`
	BinarySHA256 string     `json:"binary_sha256" doc:"SHA-256 of the macOS node binary the pairing installs."`
	ExpiresAt    time.Time  `json:"expires_at"`
	NodeID       *string    `json:"node_id,omitempty" doc:"The node the pairing created, once redeemed."`
	ConfirmedAt  *time.Time `json:"confirmed_at,omitempty"`
	Failure      string     `json:"failure,omitempty" enum:"unreachable,not_this_node,address_taken,address_not_allowed,no_videotoolbox,capabilities_unreadable" doc:"Why the last check of the Mac failed: the server could not reach it, something else answered at its address, another node has the address, the address is outside the local network and Tailscale, its FFmpeg failed the VideoToolbox check, or its capabilities could not be read. The pairing can still confirm while it is open."`
}

// AdminNodePairingOutput is the getAdminNodePairing response.
type AdminNodePairingOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AdminNodePairing
}

// AdminNodePairingIDInput names one pairing.
type AdminNodePairingIDInput struct {
	ID string `path:"id" pattern:"^[0-9a-f]{32}$"`
}

// NodePairingRedeem is a Mac's redeem body.
type NodePairingRedeem struct {
	Secret      string `json:"secret" minLength:"1" maxLength:"128" doc:"The pairing's one-time secret, from its pairing text."`
	InstallID   string `json:"install_id" minLength:"16" maxLength:"128" doc:"A random ID the installer keeps for this install attempt; a retry with the same ID gets the same node with a new key."`
	NodeVersion string `json:"node_version,omitempty" maxLength:"256"`
	Port        int    `json:"port" minimum:"1" maximum:"65535" doc:"The port the node will listen on."`
}

// NodePairingRedeemInput is the redeemNodePairing request.
type NodePairingRedeemInput struct {
	ID   string `path:"id" pattern:"^[0-9a-f]{32}$"`
	Body NodePairingRedeem
}

// NodePairingRedeemed is the node a redeem created and its key.
type NodePairingRedeemed struct {
	NodeID  string `json:"node_id"`
	NodeKey string `json:"node_key" doc:"The node's key. Shown only in this response."`
}

// NodePairingRedeemedOutput is the redeemNodePairing response.
type NodePairingRedeemedOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         NodePairingRedeemed
}

func adminNodePairingOf(p *nodepool.Pairing, now time.Time) AdminNodePairing {
	view := AdminNodePairing{ID: p.ID, State: p.State(now), Name: p.Name, CoreURL: p.CoreURL, AddressMode: p.AddressMode,
		BinarySHA256: p.BinarySHA256, ExpiresAt: p.ExpiresAt, ConfirmedAt: p.ConfirmedAt, Failure: p.Failure}
	if p.NodeID != nil {
		id := strconv.Itoa(*p.NodeID)
		view.NodeID = &id
	}
	return view
}

func nodePairingProblem(err error) *Problem {
	switch {
	case errors.Is(err, nodepool.ErrPairingNotFound):
		return NewProblem(TypeNotFound, "Pairing not found.")
	case errors.Is(err, nodepool.ErrPairingClosed):
		return NewProblem(TypeNodePairingClosed, "This pairing has expired, was revoked, or is already used. Start a new pairing from Add Transcode in Admin.")
	case errors.Is(err, nodepool.ErrPairingSecret):
		return NewProblem(TypePermissionDenied, "The pairing secret does not match. Copy the command or pairing text again from Admin.")
	case errors.Is(err, nodepool.ErrPairingClaimed):
		return NewProblem(TypeConflict, "Another Mac already used this pairing. Start a new pairing from Add Transcode in Admin.")
	case errors.Is(err, nodepairing.ErrNoDarwinBinary):
		return NewProblem(TypeCapabilityNotConfigured, "This server build has no macOS node to install.")
	case errors.Is(err, nodepool.ErrInvalidNodeInput):
		return NewProblem(TypeValidationFailed, err.Error())
	default:
		return unavailable("node pairing")
	}
}

func registerNodePairings(reg *Registry) {
	registerAdminNodePairings(reg)
	registerNodePairingRedeem(reg)
	registerNodePairingBinary(reg)
}

func registerAdminNodePairings(reg *Registry) {
	pairings := func() NodePairingService { return reg.deps.NodePairings }
	create := Operation{Operation: humaOp("POST", Prefix+"/admin/node-pairings", "createAdminNodePairing", "admin-nodes",
		"Start adding a Mac as a transcode node. Returns a one-time pairing: a Terminal command and the same pairing as one line for the Silo Node app, both shown only here. The Mac redeems it within an hour for a node, created disabled and reading media through the API servers; the server then checks the Mac's address, reads its capabilities, and enables it once they show VideoToolbox. Watch the result with getAdminNodePairing."),
		Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}
	create.DefaultStatus = http.StatusCreated
	create.Errors = []int{http.StatusConflict}
	Register(reg, create, func(ctx context.Context, in *AdminNodePairingCreateInput) (*AdminNodePairingCreatedOutput, error) {
		service := pairings()
		if service == nil {
			return nil, unavailable("node pairing")
		}
		var createdBy *int
		if claims := claimsFrom(ctx); claims != nil && claims.UserID > 0 {
			id := claims.UserID
			createdBy = &id
		}
		minted, err := service.Mint(ctx, nodepairing.MintRequest{CoreURL: in.Body.CoreURL, SPKISHA256: in.Body.SPKISHA256,
			PinnedURL: in.Body.PinnedURL, Name: in.Body.Name, Group: in.Body.Group, MaxJobs: in.Body.MaxJobs, CreatedBy: createdBy})
		if err != nil {
			return nil, nodePairingProblem(err)
		}
		return &AdminNodePairingCreatedOutput{CacheControl: nodePairingCacheControl, Body: AdminNodePairingCreated{
			AdminNodePairing: adminNodePairingOf(minted.Pairing, time.Now()),
			PairingText:      minted.PairingText, Command: minted.Command,
		}}, nil
	})

	Register(reg, Operation{Operation: humaOp("GET", Prefix+"/admin/node-pairings/{id}", "getAdminNodePairing", "admin-nodes",
		"Read a pairing's state, for the Mac choice of Add Transcode Node: whether the Mac redeemed it, and whether the server reached the Mac and enabled its node."),
		Class: ClassActingAdmin, ServiceBacked: true}, func(ctx context.Context, in *AdminNodePairingIDInput) (*AdminNodePairingOutput, error) {
		service := pairings()
		if service == nil {
			return nil, unavailable("node pairing")
		}
		p, err := service.Get(ctx, in.ID)
		if err != nil {
			return nil, nodePairingProblem(err)
		}
		return &AdminNodePairingOutput{CacheControl: nodePairingCacheControl, Body: adminNodePairingOf(p, time.Now())}, nil
	})

	revoke := Operation{Operation: humaOp("DELETE", Prefix+"/admin/node-pairings/{id}", "revokeAdminNodePairing", "admin-nodes",
		"Close an unconfirmed pairing so its command and pairing text stop working, and delete the disabled node it already created. A confirmed pairing is left as it is; remove its node in Admin like any node."),
		Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNaturalIdempotent}
	revoke.DefaultStatus = http.StatusNoContent
	Register(reg, revoke, func(ctx context.Context, in *AdminNodePairingIDInput) (*struct{}, error) {
		service := pairings()
		if service == nil {
			return nil, unavailable("node pairing")
		}
		if err := service.Revoke(ctx, in.ID); err != nil {
			return nil, nodePairingProblem(err)
		}
		return nil, nil
	})
}

func registerNodePairingRedeem(reg *Registry) {
	pairings := func() NodePairingService { return reg.deps.NodePairings }
	redeem := Operation{Operation: humaOp("POST", Prefix+"/node-pairings/{id}/redeem", "redeemNodePairing", "node-pairing",
		"Trade a pairing's one-time secret for a transcode node and its key. The Mac's installer calls this; it is not for people. The first redeem claims the pairing for its install_id and creates the node, disabled, on a placeholder address. A client never repeats it on its own: a redeem with the same install_id before the node is confirmed returns the same node with a new key, and the key an earlier answer carried stops working. Running the installer again with that install_id is the recovery after a lost answer. Ten wrong secrets revoke the pairing. Refused while the server runs as a public demo."),
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: nodePairingBucket, RetrySafety: RetrySafetyNonRetryable}
	redeem.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone}
	Register(reg, redeem, func(ctx context.Context, in *NodePairingRedeemInput) (*NodePairingRedeemedOutput, error) {
		service := pairings()
		if service == nil {
			return nil, unavailable("node pairing")
		}
		if demo, err := demoMode(ctx, reg.deps.DemoSettings); err != nil || demo {
			return nil, NewProblem(TypePermissionDenied, "A demo server cannot add nodes.")
		}
		result, err := service.Redeem(ctx, nodepool.RedeemInput{ID: in.ID, Secret: in.Body.Secret, InstallID: in.Body.InstallID,
			NodeVersion: in.Body.NodeVersion, Port: in.Body.Port})
		if err != nil {
			return nil, nodePairingProblem(err)
		}
		return &NodePairingRedeemedOutput{CacheControl: nodePairingCacheControl,
			Body: NodePairingRedeemed{NodeID: strconv.Itoa(result.NodeID), NodeKey: result.NodeKey}}, nil
	})
}

func registerNodePairingBinary(reg *Registry) {
	pairings := func() NodePairingService { return reg.deps.NodePairings }
	binary := humaOp("GET", Prefix+"/node-pairings/{id}/binary", "downloadNodePairingBinary", "node-pairing",
		"Download the macOS node binary a pairing names, until the pairing expires or is revoked, when this server's binary has that SHA-256 (in either letter case). The pairing's public ID is the only credential: the binary is the same for every server on this build, and the command checks it against the digest Admin showed. Failures are problem documents. 409: an API server on another build answered; get a new command. 404: no such pairing, an expired or revoked one, another digest, or no binary on this build. 429: past the node_pairing budget.")
	binary.Parameters = []*huma.Param{
		{Name: "id", In: paramInPath, Required: true, Schema: &huma.Schema{Type: huma.TypeString, Pattern: pairingIDPattern.String()}},
		{Name: "sha256", In: artworkParamQuery, Required: true, Schema: &huma.Schema{Type: huma.TypeString, Pattern: sha256Pattern.String()}},
	}
	problem := func(description string) *huma.Response {
		return &huma.Response{Description: description, Content: map[string]*huma.MediaType{
			problemContentType: {Schema: reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")},
		}}
	}
	// 429 and 503 come from the shared gates (RawImpliedStatuses), as
	// problem documents too.
	binary.Responses = map[string]*huma.Response{
		"200": {Description: "The node binary.", Content: map[string]*huma.MediaType{directMediaBinary: {Schema: &huma.Schema{Type: huma.TypeString, Format: artworkBinaryFormat}}}},
		"404": problem("No open pairing, or no binary on this build."),
		"409": problem("This API server has another binary."),
	}
	RegisterRaw(reg, RawOperation{
		Operation: Operation{Operation: binary, Class: ClassPublic, ServiceBacked: true, RateLimitBucket: nodePairingBucket, Untimed: true},
		Protocol:  "node-binary",
		Reason:    "A curl in Terminal downloads tens of megabytes of executable; bytes must not pass through JSON encoding, compression or response buffering.",
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, want := chi.URLParam(r, "id"), r.URL.Query().Get("sha256")
		notFound := func() { writeProblem(w, r, NewProblem(TypeNotFound, "Pairing not found.")) }
		service := pairings()
		if service == nil || !pairingIDPattern.MatchString(id) || !sha256Pattern.MatchString(want) {
			notFound()
			return
		}
		if demo, err := demoMode(r.Context(), reg.deps.DemoSettings); err != nil || demo {
			notFound()
			return
		}
		// The pairing's ID opens only its own binary, and only until the
		// pairing expires, confirmed or not.
		p, err := service.Get(r.Context(), id)
		if err != nil || p.RevokedAt != nil || !time.Now().Before(p.ExpiresAt) || !strings.EqualFold(p.BinarySHA256, want) {
			notFound()
			return
		}
		f, modTime, err := service.OpenBinary(want)
		switch {
		case errors.Is(err, nodepairing.ErrBinaryChanged):
			writeProblem(w, r, NewProblem(TypeConflict, "This server is on another build. Get a new command from Admin."))
			return
		case err != nil:
			notFound()
			return
		}
		defer func() { _ = f.Close() }()
		ServeNodeBinary(w, r, f, modTime)
	}))
}

// ServeNodeBinary streams a node binary with a rolling write deadline, so a
// slow link is not cut by the listener's absolute WriteTimeout, and without
// caching.
func ServeNodeBinary(w http.ResponseWriter, r *http.Request, f *os.File, modTime time.Time) {
	info, err := f.Stat()
	if err != nil {
		writeProblem(w, r, unavailable("node binary"))
		return
	}
	sw := httpstream.NewRollingDeadlineWriter(w)
	sw.Header().Set("Content-Type", directMediaBinary)
	sw.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	sw.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	sw.Header().Set("Cache-Control", nodePairingCacheControl)
	sw.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(sw, f)
}
