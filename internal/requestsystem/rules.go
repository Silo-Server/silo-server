package requestsystem

import (
	"context"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const (
	phaseUnset     = pluginv1.RequestPhase_REQUEST_PHASE_UNSPECIFIED
	phaseWaiting   = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	phaseWorking   = pluginv1.RequestPhase_REQUEST_PHASE_WORKING
	phaseDone      = pluginv1.RequestPhase_REQUEST_PHASE_DONE
	phaseAttention = pluginv1.RequestPhase_REQUEST_PHASE_ATTENTION
	phaseEnded     = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
	phaseRemoved   = pluginv1.RequestPhase_REQUEST_PHASE_REMOVED

	approvalUnset     = pluginv1.RequestApproval_REQUEST_APPROVAL_UNSPECIFIED
	approvalNotNeeded = pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED
	approvalPending   = pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING
	approvalGranted   = pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED
	approvalDeclined  = pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED

	kindCreate  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	kindApprove = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	kindDecline = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	kindCancel  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	kindRetry   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY
	kindOther   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_OTHER

	problemStale      = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE
	problemDuplicate  = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE
	problemPermission = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION
	problemLimit      = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT
	problemApproval   = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL
)

// problem is a commit the rules or another change refused. It travels as an
// error inside this package and leaves it in the response.
type problem struct {
	index      int
	code       pluginv1.RequestCommitProblemCode
	permission string
	recordID   string
}

func (p *problem) Error() string { return p.code.String() }

func (p *problem) proto() *pluginv1.RequestCommitProblem {
	return &pluginv1.RequestCommitProblem{Code: p.code, WriteIndex: int32(p.index), Permission: p.permission, RecordId: p.recordID} //nolint:gosec // an index below MaxWrites
}

// effect is one write after the rules: the record as it will be stored.
type effect struct {
	index int
	old   *stored // nil for a create
	next  *stored // nil for a delete
	// charge are the permissions that take a slot of their limits, and grants
	// what the requester holds.
	charge []string
	grants map[string]Grant
}

// delivered reports phases a request reaches only by being carried out.
func delivered(phase pluginv1.RequestPhase) bool {
	return phase == phaseWorking || phase == phaseDone || phase == phaseRemoved
}

// create applies the rules to a new record of the person acting.
func (c *commit) create(ctx context.Context, index int, write *pluginv1.RequestRecord) (*effect, error) {
	if c.action == nil {
		return nil, &InvalidWriteError{index, "a create needs the act token of the action it answers"}
	}
	// It would belong to the approver, who asked for nothing.
	if kind := c.action.kind; kind != kindCreate && kind != kindRetry && kind != kindOther {
		return nil, &InvalidWriteError{index, "approving, declining or canceling a request does not create one"}
	}
	if c.action.kind != kindCreate {
		// An approver retrying someone's request asks for nothing themselves,
		// and Silo did not check them as a requester.
		var own bool
		if err := c.tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM request_system_records WHERE plugin_id = $1 AND capability_id = $2 AND id = $3 AND user_id = $4)`,
			c.owner.PluginID, c.owner.CapabilityID, c.action.recordID, c.action.person.AccountID).Scan(&own); err != nil {
			return nil, fmt.Errorf("reading whose request an action is about: %w", err)
		}
		if !own {
			return nil, &InvalidWriteError{index, "an action on someone else's request does not create one"}
		}
	}
	if reason := checkTitle(write); reason != "" {
		return nil, &InvalidWriteError{index, reason}
	}
	keys := TitleKeys(write.GetTitle())
	// Silo checked this title against the person's rating limit. Another one
	// was never checked.
	if !sameTitle(c.action.titleKeys, keys) {
		return nil, &InvalidWriteError{index, "the title is not the one the action is about"}
	}
	next := &stored{
		RequestRecord: &pluginv1.RequestRecord{Title: write.GetTitle(), Origin: c.action.origin, Seasons: sortedSet(write.GetSeasons()), Approval: approvalNotNeeded},
		person:        c.action.person, titleKeys: keys, approved: []string{}, decided: 1,
	}
	next.setPluginFields(write)
	out := &effect{index: index, next: next}
	if err := c.checkAccess(ctx, out, next.Permissions); err != nil {
		return nil, err
	}
	next.started = delivered(next.Phase)
	if next.Phase != phaseEnded {
		out.charge = next.Permissions
	}
	return out, nil
}

// update applies the rules to a new version of old.
func (c *commit) update(ctx context.Context, index int, old *stored, write *pluginv1.RequestRecord) (*effect, error) {
	if write.GetTitle() != nil || len(write.GetSeasons()) > 0 {
		if !proto.Equal(write.GetTitle(), old.Title) || !slices.Equal(sortedSet(write.GetSeasons()), old.Seasons) {
			return nil, &InvalidWriteError{index, "title and seasons are fixed when a record is created"}
		}
	}
	if (old.Phase == phaseDone || old.Phase == phaseRemoved) && write.GetPhase() != phaseDone && write.GetPhase() != phaseRemoved {
		return nil, &InvalidWriteError{index, "a request that was delivered stays done or removed; create a new record"}
	}
	next := &stored{RequestRecord: proto.CloneOf(old.RequestRecord), person: old.person, titleKeys: old.titleKeys, approved: old.approved, decided: old.decided}
	next.setPluginFields(write)
	next.Revision++
	if err := c.decide(ctx, index, old, next); err != nil {
		return nil, err
	}

	out := &effect{index: index, old: old, next: next}
	added := slices.DeleteFunc(slices.Clone(next.Permissions), func(key string) bool { return slices.Contains(old.Permissions, key) })
	arrived, err := c.arrived(ctx, old, next)
	if err != nil {
		return nil, err
	}
	if !arrived {
		if err := c.start(ctx, out, added); err != nil {
			return nil, err
		}
	}
	unapproved := next.Approval == approvalPending || next.Approval == approvalDeclined
	if unapproved && delivered(next.Phase) || next.Approval == approvalDeclined && next.Phase != phaseEnded {
		return nil, &problem{index: index, code: problemApproval, recordID: old.Id}
	}

	if next.Phase != phaseEnded {
		out.charge = added
		if old.Phase == phaseEnded {
			out.charge = next.Permissions
		}
	}
	if next.Approval != old.Approval || (old.Phase == phaseEnded) != (next.Phase == phaseEnded) || !slices.Equal(next.Permissions, old.Permissions) {
		next.decided = next.Revision
	}
	return out, nil
}

// arrived reports a request that is done, before it was approved or started,
// because the title got into the library another way. There is nothing left to
// approve, and whether the requester may still ask for it no longer matters.
// Silo looks itself, and a request that is done never works again, so a plugin
// gets nothing ordered by it. A request that uses another permission may want
// a version the library does not have, which this cannot tell.
func (c *commit) arrived(ctx context.Context, old, next *stored) (bool, error) {
	waited := isOpen(old.Phase) && (!old.started || old.Approval == approvalPending)
	if !waited || next.Phase != phaseDone || len(next.Permissions) > 1 || c.store.inLibrary == nil {
		return false, nil
	}
	has, err := c.store.inLibrary(ctx, c.tx, next.GetTitle(), next.GetSeasons())
	if err != nil {
		return false, fmt.Errorf("looking for a requested title in the library: %w", err)
	}
	if !has {
		return false, nil
	}
	next.started = true
	if next.Approval == approvalPending {
		next.Approval, next.approved = approvalNotNeeded, []string{}
	}
	return true, nil
}

// decide applies what only a person can: approving, declining, and opening an
// ended request again. An action about another record gives this one nothing.
func (c *commit) decide(ctx context.Context, index int, old, next *stored) error {
	kind := pluginv1.RequestActionKind_REQUEST_ACTION_KIND_UNSPECIFIED
	if c.action != nil && c.action.recordID == old.Id {
		kind = c.action.kind
	}
	approves := kind == kindApprove && next.Phase != phaseEnded
	declines := kind == kindDecline && next.Phase == phaseEnded
	reopens := old.Phase == phaseEnded && next.Phase != phaseEnded
	if reopens && !approves && kind != kindRetry && kind != kindOther {
		return &InvalidWriteError{index, "only a person's action on an ended request can open it again"}
	}
	if !approves && !declines && !reopens {
		return nil
	}
	// Whoever looked at the record before its last decisive change agreed to
	// something else.
	if c.action.recordRevision < old.decided {
		return &problem{index: index, code: problemStale, recordID: old.Id}
	}
	if !approves && !declines {
		return nil
	}
	grants, err := c.grantsOf(ctx, c.action.person, old.GetTitle().GetMediaType())
	if err != nil {
		return err
	}
	if grants[PermissionApprove].Level != levelAllowed {
		return &problem{index: index, code: problemPermission, permission: PermissionApprove, recordID: old.Id}
	}
	if declines {
		next.Approval, next.approved = approvalDeclined, []string{}
		return nil
	}
	// What the approver looked at, not what this write adds.
	next.Approval, next.approved = approvalGranted, old.Permissions
	return nil
}

// start checks the requester's access when the record starts, is approved or
// is opened again, and to what it uses beyond what it did. A record that has
// not started is checked on every write, so a permission that needs approval
// by now puts it on the approver's list.
func (c *commit) start(ctx context.Context, change *effect, added []string) error {
	old, next := change.old, change.next
	started := old.started && old.Approval != approvalPending && next.Phase != phaseWaiting && next.Phase != phaseEnded
	next.started = started || delivered(next.Phase)
	reopened := old.Phase == phaseEnded && next.Phase != phaseEnded
	approved := next.Approval == approvalGranted && old.Approval != approvalGranted
	mustHold := added
	if reopened || approved || next.started && !started {
		mustHold = next.Permissions
	}
	if len(mustHold) == 0 && (started || next.Phase == phaseEnded) {
		return nil
	}
	return c.checkAccess(ctx, change, mustHold)
}

// setPluginFields replaces everything the plugin writes. The host's own
// fields in write are ignored: a plugin sends back the record it read.
func (r *stored) setPluginFields(write *pluginv1.RequestRecord) {
	// Every request uses the basic permission, or a plugin could leave it out
	// and with it the approval and the limit it carries.
	r.Permissions = sortedSet(append([]string{PermissionRequest}, write.GetPermissions()...))
	r.Phase, r.Label, r.Detail, r.Reason = write.GetPhase(), write.GetLabel(), write.GetDetail(), write.GetReason()
	r.Parts, r.Actions, r.Failed = write.GetParts(), write.GetActions(), write.GetFailed()
	r.UniqueKeys = sortedSet(write.GetUniqueKeys())
	r.DueAt, r.Data = nil, write.GetData()
	if write.GetDueAt() != nil {
		// PostgreSQL's precision, so the answer is what a later read returns.
		r.DueAt = timestamppb.New(write.GetDueAt().AsTime().Truncate(time.Microsecond))
	}
}

// checkAccess checks a record against what its requester holds now. The
// requester must hold every permission in mustHold. Any permission that needs
// approval and does not have it makes the record pending. Nothing here ever
// takes a record out of pending.
func (c *commit) checkAccess(ctx context.Context, change *effect, mustHold []string) error {
	record := change.next
	grants, err := c.grantsOf(ctx, record.person, record.GetTitle().GetMediaType())
	if err != nil {
		return err
	}
	change.grants = grants
	for _, key := range mustHold {
		if !grants[key].held() {
			return &problem{index: change.index, code: problemPermission, permission: key, recordID: record.Id}
		}
	}
	unapproved := slices.ContainsFunc(record.Permissions, func(key string) bool {
		return grants[key].Level == levelApproval && !slices.Contains(record.approved, key)
	})
	if unapproved && record.Approval != approvalDeclined {
		record.Approval = approvalPending
	}
	if change.old == nil && record.Approval == approvalPending && delivered(record.Phase) {
		return &problem{index: change.index, code: problemApproval}
	}
	return nil
}

// grantsOf asks the resolver once per person and media type in a commit.
func (c *commit) grantsOf(ctx context.Context, person Person, mediaType string) (map[string]Grant, error) {
	key := grantKey{person, mediaType}
	if grants, ok := c.resolved[key]; ok {
		return grants, nil
	}
	grants, err := c.store.grants.ResolveGrants(ctx, c.tx, c.owner, person, mediaType)
	if err != nil {
		return nil, fmt.Errorf("resolving request permissions: %w", err)
	}
	c.resolved[key] = grants
	return grants, nil
}

type grantKey struct {
	person    Person
	mediaType string
}
