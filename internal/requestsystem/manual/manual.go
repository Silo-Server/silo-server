// Package manual runs requests that an administrator fills by hand. It uses
// the same host, actions and library events as an installed request plugin.
package manual

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/library"
)

const Name = "Manual requests"

var Owner = requestsystem.Owner{PluginID: requestsystem.ManualPluginID, CapabilityID: "requests"}

func Description() *v1.DescribeRequestSystemResponse {
	return &v1.DescribeRequestSystemResponse{Ready: true, MediaTypes: []string{contract.MediaMovie, contract.MediaSeries}}
}

type Plugin struct {
	host pluginhost.RequestServices
	pool *pgxpool.Pool
}

func New(host pluginhost.RequestServices, pool *pgxpool.Pool) *Plugin {
	return &Plugin{host: host, pool: pool}
}

// The host looks up both supported media types itself.
func (*Plugin) FindTitles(context.Context, *v1.FindRequestTitlesRequest) (*v1.FindRequestTitlesResponse, error) {
	return &v1.FindRequestTitlesResponse{}, nil
}

const (
	create  = v1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	approve = v1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	decline = v1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	cancel  = v1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	waiting = v1.RequestPhase_REQUEST_PHASE_WAITING
	ended   = v1.RequestPhase_REQUEST_PHASE_ENDED
	done    = v1.RequestPhase_REQUEST_PHASE_DONE
	removed = v1.RequestPhase_REQUEST_PHASE_REMOVED
	pending = v1.RequestApproval_REQUEST_APPROVAL_PENDING
)

func actions(needsApproval bool) []*v1.RequestAction {
	var out []*v1.RequestAction
	if needsApproval {
		out = append(out, &v1.RequestAction{Id: "approve", Kind: approve, Style: "primary"},
			&v1.RequestAction{Id: "decline", Kind: decline, Style: "danger", NeedsInput: true})
	}
	return append(out, &v1.RequestAction{Id: "cancel", Kind: cancel, Style: "danger", ConfirmText: "Cancel this request?"})
}

func (p *Plugin) Act(ctx context.Context, req *v1.RequestActionRequest) (*v1.RequestActionResponse, error) {
	if req.GetKind() == create {
		return p.create(ctx, req)
	}
	records, err := p.host.GetRecords(ctx, Owner, []string{req.GetRecordId()})
	if err != nil {
		return nil, err
	}
	if len(records) != 1 || !slices.ContainsFunc(records[0].Actions, func(a *v1.RequestAction) bool {
		return a.Id == req.GetActionId() && a.Kind == req.GetKind()
	}) {
		return stale(req.GetRecordId()), nil
	}
	r := records[0]
	if req.GetPreview() {
		form := &v1.RequestForm{}
		if req.GetKind() == decline {
			form.Fields = []*v1.RequestField{{Id: "reason", Type: "text", Label: "Reason", Help: "Shown to the requester."}}
		}
		return preview(form), nil
	}
	switch req.GetKind() {
	case approve:
		r.Actions, r.DueAt = actions(false), timestamppb.Now()
	case decline:
		reason := strings.TrimSpace(req.GetValues().GetFields()["reason"].GetStringValue())
		if utf8.RuneCountInString(reason) > contract.MaxTextRunes || strings.ContainsFunc(reason, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
			return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Invalid{Invalid: &v1.RequestInvalid{FieldErrors: map[string]string{"reason": "Use up to 500 characters."}}}}, nil
		}
		r.Phase, r.Actions, r.DueAt, r.Reason = ended, nil, nil, reason
	case cancel:
		withdraw(r)
	default:
		return stale(r.Id), nil
	}
	return p.saveAction(ctx, req, r)
}

func (p *Plugin) create(ctx context.Context, req *v1.RequestActionRequest) (*v1.RequestActionResponse, error) {
	t := req.GetTitle()
	// CheckTitleRequest already resolved the TMDB ID and validated the title.
	id := t.GetExternalIds()["tmdb"]
	if id == "" || !requestsystem.LooksUp(t.GetMediaType()) {
		return refuse("unknown_title", "This title cannot be requested."), nil
	}
	key := t.MediaType + ":tmdb:" + id
	viewer := req.GetViewer()
	facts, err := p.facts(ctx, t, viewer.GetAccountId(), viewer.GetProfileId())
	if err != nil {
		return nil, err
	}
	today := time.Now().UTC().Format(time.DateOnly)
	seasons, ok := selectedSeasons(req)
	if !ok {
		return refuse("invalid_seasons", "Choose a valid season."), nil
	}
	var picker *v1.RequestField
	if req.GetPreview() && t.MediaType == contract.MediaSeries && len(req.Seasons) == 0 && len(req.TitleSeasons) > 0 && len(req.TitleSeasons) <= contract.MaxOptions {
		picker = seasonPicker(req, seasons, facts, today)
	}
	// A series can be current through every aired episode while TMDB already
	// lists another season that someone can request separately.
	if len(seasons) != 0 || !slices.ContainsFunc(picker.GetOptions(), func(o *v1.RequestFieldOption) bool { return o.DisabledReason == "" }) {
		available, err := p.available(ctx, t, seasons, facts, today)
		if err != nil {
			return nil, err
		}
		if available {
			return refuse(contract.RefusedAvailable, "This title is already in your library."), nil
		}
	}
	if req.GetPreview() {
		// A title can already be requested by another person whose record
		// the viewer cannot see. Commit enforces this again on submission.
		open, _, err := p.host.FindRecords(ctx, Owner, &v1.FindRequestRecordsRequest{
			By: &v1.FindRequestRecordsRequest_UniqueKey{UniqueKey: key}, OpenOnly: true,
		})
		if err != nil {
			return nil, err
		}
		if len(open) > 0 {
			return alreadyRequested(), nil
		}
		form := &v1.RequestForm{}
		if picker != nil {
			form.Fields = []*v1.RequestField{picker}
		}
		return preview(form), nil
	}
	// Silo checks grants at commit. Recheck the resulting approval on the
	// initial due event in case the policy changed while creating the record.
	needsApproval := slices.ContainsFunc(viewer.GetGrants(), func(g *v1.RequestGrant) bool {
		return g.Key == contract.PermissionRequest && g.Level == v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	})
	r := &v1.RequestRecord{Title: t, Seasons: seasons, UniqueKeys: []string{key}, Phase: waiting, Actions: actions(needsApproval), DueAt: timestamppb.Now()}
	if req.GetOrigin() == "watchlist" {
		r.UniqueKeys = append(r.UniqueKeys, "watchlist:"+key)
	}
	return p.saveAction(ctx, req, r)
}

func selectedSeasons(req *v1.RequestActionRequest) ([]int32, bool) {
	seasons := slices.Clone(req.GetSeasons())
	if field := req.GetValues().GetFields()["seasons"]; field != nil {
		// A catalog action already names the exact season Silo verified.
		if len(seasons) != 0 || field.GetListValue() == nil {
			return nil, false
		}
		for _, v := range field.GetListValue().GetValues() {
			n, err := strconv.ParseInt(v.GetStringValue(), 10, 32)
			if err != nil {
				return nil, false
			}
			seasons = append(seasons, int32(n))
		}
	}
	if len(seasons) > 0 && req.GetTitle().GetMediaType() != contract.MediaSeries {
		return nil, false
	}
	for _, n := range seasons {
		if n < 0 || n > 100000 || (len(req.TitleSeasons) > 0 && !slices.ContainsFunc(req.TitleSeasons, func(s *v1.RequestTitleSeason) bool { return n == s.Number })) {
			return nil, false
		}
	}
	slices.Sort(seasons)
	return slices.Compact(seasons), true
}

func seasonPicker(req *v1.RequestActionRequest, selected []int32, facts *v1.LibraryTitleFacts, today string) *v1.RequestField {
	field := &v1.RequestField{
		Id: "seasons", Type: "multiselect", Label: "Seasons",
		Help: "Leave unselected to request the whole series (without specials).",
	}
	var defaults []*structpb.Value
	for _, s := range req.TitleSeasons {
		o := &v1.RequestFieldOption{Value: strconv.Itoa(int(s.Number)), Label: fmt.Sprintf("Season %d", s.Number)}
		if s.Number == 0 {
			o.Label = "Specials"
		}
		if library.CompleteSeasons(facts, []int32{s.Number}, today) {
			o.DisabledReason = "Already in your library"
		} else if slices.Contains(selected, s.Number) {
			defaults = append(defaults, structpb.NewStringValue(o.Value))
		}
		field.Options = append(field.Options, o)
	}
	if len(defaults) > 0 {
		field.DefaultValue = structpb.NewListValue(&structpb.ListValue{Values: defaults})
	}
	return field
}

func (p *Plugin) saveAction(ctx context.Context, req *v1.RequestActionRequest, r *v1.RequestRecord) (*v1.RequestActionResponse, error) {
	saved, problem, err := p.save(ctx, r, req.GetActToken())
	if err != nil {
		return nil, err
	}
	if problem != nil {
		switch problem.Code {
		case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE:
			return stale(req.GetRecordId()), nil
		case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE:
			return alreadyRequested(), nil
		case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT:
			return refuse("limit", "You have reached your request limit."), nil
		default:
			return refuse("not_allowed", "This action is no longer allowed."), nil
		}
	}
	switch req.GetKind() {
	case create:
		p.notify(ctx, saved, "approvers", "submitted", "was requested.")
	case approve:
		p.notify(ctx, saved, "requester", "approved", "was approved.")
	case decline:
		p.notify(ctx, saved, "requester", "declined", "was declined.")
	}
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Done{Done: &v1.RequestDone{RecordIds: []string{saved.Id}}}}, nil
}

func (p *Plugin) save(ctx context.Context, r *v1.RequestRecord, token string) (*v1.RequestRecord, *v1.RequestCommitProblem, error) {
	write := &v1.RequestRecordWrite{Write: &v1.RequestRecordWrite_Update{Update: r}}
	if r.Id == "" {
		write.Write = &v1.RequestRecordWrite_Create{Create: r}
	}
	response, err := p.host.Commit(ctx, Owner, &v1.CommitRequestRecordsRequest{Writes: []*v1.RequestRecordWrite{write}, ActToken: token})
	if err != nil || response.GetProblem() != nil {
		return nil, response.GetProblem(), err
	}
	if len(response.GetRecords()) != 1 {
		return nil, nil, errors.New("manual requests: missing saved record")
	}
	return response.Records[0], nil, nil
}

func (p *Plugin) notify(ctx context.Context, r *v1.RequestRecord, audience, kind, message string) {
	title := []rune(r.GetTitle().GetName())
	if len(title) > contract.MaxTextRunes-32 {
		title = append(title[:contract.MaxTextRunes-33], '…')
	}
	notice := &v1.NotifyRequestRequest{RecordId: r.Id, Audience: audience, Kind: kind, DedupeKey: kind, Text: fmt.Sprintf("“%s” %s", string(title), message)}
	if err := p.host.NotifyRequest(ctx, Owner, notice); err != nil {
		slog.WarnContext(ctx, "could not send a manual request notification", "kind", kind, "err", err)
	}
}

func withdraw(r *v1.RequestRecord) {
	r.Phase, r.Label, r.Actions, r.DueAt = ended, "Cancelled", nil, nil
}

func preview(form *v1.RequestForm) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Form{Form: form}}
}
func refuse(code, message string) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Refused{Refused: &v1.RequestRefused{Code: code, Message: message}}}
}
func alreadyRequested() *v1.RequestActionResponse {
	return refuse(contract.RefusedRequested, "This title is already requested.")
}
func stale(id string) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Stale{Stale: &v1.RequestStale{RecordId: id}}}
}
