package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// A write that changes who has which TV channels is saved only as an
// administrator reviewed it. An operation that can make one sets
// ReviewsLiveAccess. Its store runs the write, compares everyone's access, and
// refuses it with the review; Register's wrapper here turns that into the
// problem, whatever the operation's own error mapping would make of it.

// liveAccessReviewHeader carries the token of the review a write was
// approved by, or liveAccessPreview.
const liveAccessReviewHeader = "Silo-Live-Access-Review"

// liveAccessPreview asks for the review of a write and stores nothing.
const liveAccessPreview = "preview"

// Bounds of a review in an answer. Its token stands for all of it.
const (
	liveAccessReviewProfiles = 200
	liveAccessReviewChannels = liveaccess.ListedChannels
)

// LiveAccessReviewer puts the review of a write on its context
// (handlers.TVAdminHandler.ReviewLiveAccess).
type LiveAccessReviewer interface {
	ReviewLiveAccess(ctx context.Context, token string, preview bool) context.Context
}

type liveAccessRequestKey struct{}

// liveAccessRequest is what a review needs of a request.
type liveAccessRequest struct {
	header, uri string
	body        *bytes.Buffer
}

// reviewLiveAccess completes the declaration of an operation that can change
// who has which channels.
func reviewLiveAccess(op *Operation) {
	op.Parameters = append(op.Parameters, &huma.Param{Name: liveAccessReviewHeader, In: "header",
		Description: "Whether a write that changes who has which TV channels was reviewed. Without it such a write changes nothing and answers 409 live_access_review_required with the review. Send the review's token to save exactly that, or preview to get the review of any write and store nothing. It counts only while getAdminTVLiveAccess reports active.",
		Schema:      &huma.Schema{Type: huma.TypeString, MaxLength: ptr(64)}})
	op.Errors = append(op.Errors, http.StatusConflict)
	op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
		uri, body := ctx.URL(), new(bytes.Buffer)
		if r, _ := humachi.Unwrap(ctx); r.Body != nil {
			r.Body = keptBody{io.TeeReader(r.Body, body), r.Body}
		}
		next(huma.WithValue(ctx, liveAccessRequestKey{}, liveAccessRequest{header: ctx.Header(liveAccessReviewHeader),
			uri: ctx.Method() + " " + uri.RequestURI(), body: body}))
	})
}

// withLiveAccessReview runs handler with its writes reviewed.
func withLiveAccessReview[I, O any](reg *Registry, handler func(context.Context, *I) (*O, error)) func(context.Context, *I) (*O, error) {
	return func(ctx context.Context, in *I) (*O, error) {
		if reg.deps.LiveAccessReviewer == nil {
			return handler(ctx, in)
		}
		request, _ := ctx.Value(liveAccessRequestKey{}).(liveAccessRequest)
		token := request.header
		refused := &tv.AccessReviewHolder{Request: request.uri + "\n" + requestBody(request.body.Bytes())}
		ctx = tv.HoldAccessReview(reg.deps.LiveAccessReviewer.ReviewLiveAccess(ctx, token, token == liveAccessPreview), refused)
		out, err := handler(ctx, in)
		if review := refused.Review(); err != nil && review != nil {
			p := NewProblem(TypeLiveAccessReviewRequired, "This changes who has which TV channels. Review the change, then save it with the review's token.")
			p.LiveAccessReview = liveAccessReviewOf(review)
			return nil, p
		}
		return out, err
	}
}

// keptBody is a request's body that keeps what the handler read of it.
type keptBody struct {
	io.Reader
	io.Closer
}

// requestBody is a JSON body as one text, whatever the order of its members:
// two writes can do the same to everyone's access today and differ in what they
// store, such as a playlist group that has no channel yet. It is the body as
// sent, because an input loses whether a member was null or absent.
func requestBody(raw []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body any
	if err := decoder.Decode(&body); err != nil {
		return string(raw)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return string(raw)
	}
	return string(data)
}

// documentLiveAccessReview gives an operation's 409 a schema of its own: the
// shared Problem with the review. Only operations an administrator alone may
// call carry it, so the shared Problem doesn't say that it exists.
func documentLiveAccessReview(oapi *huma.OpenAPI, op Operation) {
	registered := registeredOperation(oapi, op)
	if registered == nil || registered.Responses["409"] == nil {
		return
	}
	const name = "LiveAccessReviewProblem"
	schemas := oapi.Components.Schemas
	if schemas.Map()[name] == nil {
		problem := *schemas.Map()["Problem"]
		problem.Properties = maps.Clone(problem.Properties)
		review := *schemas.Schema(reflect.TypeFor[LiveAccessReview](), true, "LiveAccessReview")
		problem.Properties["live_access_review"] = &review
		problem.Description = "A problem that on live_access_review_required carries what the write does to who has which TV channels"
		schemas.Map()[name] = &problem
	}
	registered.Responses["409"].Content = map[string]*huma.MediaType{problemContentType: {Schema: &huma.Schema{Ref: "#/components/schemas/" + name}}}
}

// LiveAccessReview is what a write does to who has which TV channels.
type LiveAccessReview struct {
	Token         string                     `json:"token" maxLength:"64" doc:"Send it in Silo-Live-Access-Review to save exactly this. It stands for the whole result, also where the lists here are cut short"`
	ChangesAccess bool                       `json:"changes_access" doc:"False in a preview of a write that needs no review"`
	Profiles      []LiveAccessProfileChange  `json:"profiles" doc:"The profiles it changes something for, at most 200. Empty, never null"`
	ProfileCount  int                        `json:"profile_count" doc:"How many there are in all"`
	Allowed       []LiveAccessCollectionList `json:"allowed" doc:"Channels from playlist groups that saving allows for kids and limited profiles, by collection. Empty, never null"`
	Channels      []LiveAccessChannel        `json:"channels" doc:"Every channel the lists here name. Empty, never null"`
}

// LiveAccessChannel names a channel.
type LiveAccessChannel struct {
	ID       ID     `json:"id"`
	Number   string `json:"number"`
	Name     string `json:"name"`
	SourceID ID     `json:"source_id"`
}

// LiveAccessChannelList is a list of channels, cut short when it is long.
type LiveAccessChannelList struct {
	Count      int  `json:"count" doc:"How many there are in all"`
	ChannelIDs []ID `json:"channel_ids" doc:"At most 50 of them, in lineup order. Empty, never null"`
}

// LiveAccessCollectionList is a collection's channels.
type LiveAccessCollectionList struct {
	CollectionID   ID     `json:"collection_id"`
	CollectionName string `json:"collection_name"`
	LiveAccessChannelList
}

// LiveAccessLimits are the limits that decide which programs play.
type LiveAccessLimits struct {
	ContentRating      string `json:"content_rating" doc:"The rating limit Live applies, empty for none. A kids profile without one has PG"`
	AdvisoryAge        int    `json:"advisory_age" doc:"The advisory age limit, 0 for none"`
	RequireAdvisoryAge bool   `json:"require_advisory_age"`
}

// LiveAccessProfileChange is what a write does to one profile.
type LiveAccessProfileChange struct {
	UserID      ID     `json:"user_id"`
	UserName    string `json:"user_name"`
	ProfileID   ID     `json:"profile_id"`
	ProfileName string `json:"profile_name"`
	Before      int    `json:"before" doc:"Channels it can watch now"`
	After       int    `json:"after" doc:"Channels it can watch once this is saved"`

	Added        LiveAccessChannelList `json:"added"`
	Removed      LiveAccessChannelList `json:"removed"`
	AddedLater   LiveAccessChannelList `json:"added_later" doc:"Added, and switched off now"`
	RemovedLater LiveAccessChannelList `json:"removed_later" doc:"Removed, and switched off now"`
	Opened       LiveAccessChannelList `json:"unrated_opened" doc:"Live channels it keeps, on which programs without a rating now play"`
	Closed       LiveAccessChannelList `json:"unrated_closed" doc:"Live channels it keeps, on which programs without a rating no longer play"`
	Granted      LiveAccessChannelList `json:"unrated_granted" doc:"Live channels it keeps, on which programs without a rating now play whatever rating the channel gets"`
	Ungranted    LiveAccessChannelList `json:"unrated_ungranted" doc:"Live channels it keeps, on which programs without a rating now play only while the channel's own rating lets them"`
	Waiting      LiveAccessChannelList `json:"waiting" doc:"Channels that now wait until an administrator allows them"`
	Stays        []LiveAccessStay      `json:"stays" doc:"Channels it keeps although something that gave them goes, at most 50. Empty, never null"`
	StayCount    int                   `json:"stay_count" doc:"How many there are in all"`

	LimitsBefore *LiveAccessLimits `json:"limits_before,omitempty" doc:"Present when its limits change: other programs then play on the channels it keeps"`
	LimitsAfter  *LiveAccessLimits `json:"limits_after,omitempty"`
}

// LiveAccessStay is a channel that stays, and through what.
type LiveAccessStay struct {
	ChannelID ID                 `json:"channel_id"`
	Automatic bool               `json:"automatic" doc:"A virtual channel within the profile's rating limit"`
	Via       []LiveAccessTarget `json:"via" doc:"Empty, never null"`
}

// liveAccessReviewOf renders a review, its lists cut short.
func liveAccessReviewOf(review *tv.AccessReview) *LiveAccessReview {
	out := &LiveAccessReview{Token: review.Token, ChangesAccess: review.Needed(), ProfileCount: len(review.Changes),
		Profiles: []LiveAccessProfileChange{}, Allowed: []LiveAccessCollectionList{}, Channels: []LiveAccessChannel{}}
	named := map[string]struct{}{}
	name := func(id string) ID {
		if _, ok := named[id]; !ok {
			named[id] = struct{}{}
			c := review.Names.Channels[id]
			out.Channels = append(out.Channels, LiveAccessChannel{ID: ID(id), Number: c.Number, Name: c.Name, SourceID: ID(c.SourceID)})
		}
		return ID(id)
	}
	list := func(ids []string) LiveAccessChannelList {
		l := LiveAccessChannelList{Count: len(ids), ChannelIDs: []ID{}}
		for _, id := range ids[:min(len(ids), liveAccessReviewChannels)] {
			l.ChannelIDs = append(l.ChannelIDs, name(id))
		}
		return l
	}
	cut := func(l liveaccess.ChannelList) LiveAccessChannelList {
		out := list(l.IDs)
		out.Count = l.Count
		return out
	}
	for _, c := range review.Changes[:min(len(review.Changes), liveAccessReviewProfiles)] {
		p := LiveAccessProfileChange{UserID: IDFromInt(int64(c.Profile.UserID)), UserName: review.Names.Accounts[c.Profile.UserID],
			ProfileID: ID(c.Profile.ProfileID), ProfileName: review.Names.Profiles[c.Profile], Before: c.Before, After: c.After,
			Added: cut(c.Added), Removed: cut(c.Removed), AddedLater: cut(c.LaterAdded), RemovedLater: cut(c.LaterRemoved),
			Opened: cut(c.Opened), Closed: cut(c.Closed), Granted: cut(c.Granted), Ungranted: cut(c.Ungranted), Waiting: cut(c.Waiting),
			Stays: []LiveAccessStay{}, StayCount: c.Staying.Count}
		for _, s := range c.Stays {
			p.Stays = append(p.Stays, LiveAccessStay{ChannelID: name(s.ChannelID), Automatic: s.Automatic, Via: liveAccessTargetsOf(s.Via, review.Names)})
		}
		if c.Limits != nil {
			p.LimitsBefore, p.LimitsAfter = liveAccessLimitsOf(c.Limits.Before), liveAccessLimitsOf(c.Limits.After)
		}
		out.Profiles = append(out.Profiles, p)
	}
	for _, a := range review.Approvals {
		out.Allowed = append(out.Allowed, LiveAccessCollectionList{CollectionID: ID(a.CollectionID), CollectionName: review.Names.Collections[a.CollectionID],
			LiveAccessChannelList: list(a.ChannelIDs)})
	}
	return out
}

func liveAccessLimitsOf(l liveaccess.ProgramLimits) *LiveAccessLimits {
	return &LiveAccessLimits{ContentRating: l.Ceiling, AdvisoryAge: l.AdvisoryAge, RequireAdvisoryAge: l.RequireAdvisory}
}

// liveAccessReviewed are the operations under /admin/tv, beside those of live
// access itself, that are reviewed: what a collection holds, a channel's
// rating and collections, and deleting a channel, a collection or a source.
//
// Not reviewed: creating a channel, which reaches everyone whose access
// includes it as a playlist's new channel does (a limited profile has a
// virtual one only within its rating); switching anything on or off, which
// changes nobody's access; and deleting channels by filter, which only takes
// away and isn't one write a token could stand for. Nor are a sign-in
// provider's group rules, saved or given accounts: they go on placing accounts
// at every sign-in, which nobody reviews. Handing one account to them is. Nor is
// creating or deleting an account or a profile: a new one has what its group or
// account has, which was reviewed.
var liveAccessReviewed = map[string]bool{
	"deleteAdminTVChannel":             true,
	"deleteAdminTVCollection":          true,
	"deleteAdminTVSource":              true,
	"replaceAdminTVChannelCollections": true,
	"replaceAdminTVCollectionChannels": true,
	"replaceAdminTVCollectionContents": true,
	"unfollowAdminTVCollection":        true,
	"updateAdminTVChannel":             true,
	"bulkUpdateAdminTVChannels":        true,
}
