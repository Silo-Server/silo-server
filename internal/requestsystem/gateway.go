package requestsystem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
)

const (
	// ActTimeout bounds one Act call. A person is waiting.
	ActTimeout = 20 * time.Second
	// actLease outlives the call, so an action that ran out of time cannot
	// run a second time beside the first.
	actLease = ActTimeout + 10*time.Second
	// finishTimeout bounds saving a result after the call.
	finishTimeout = 10 * time.Second
	dueBatch      = 20
)

var (
	// ErrActionRunning reports a repeated key whose first call is not over.
	ErrActionRunning = errors.New("the action is still running")
	// ErrPluginFailed reports a plugin that did not answer an action, or
	// answered with something no client can use, and committed nothing.
	ErrPluginFailed = errors.New("the request plugin did not answer")
)

// Plugin is a running request system. *pluginhost.RequestSystemClient
// implements it.
type Plugin interface {
	Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error)
	Handle(ctx context.Context, events []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error)
	FindTitles(ctx context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error)
}

// Act has the plugin perform one action and returns the result to give the
// person. The caller has verified the viewer and that they may take the
// action.
//
// Once started, the action runs to its end even when the person's client goes
// away: a repeated key then finds the result.
func (s *Store) Act(ctx context.Context, owner Owner, plugin Plugin, req *pluginv1.RequestActionRequest, source Source) (*pluginv1.RequestActionResponse, error) {
	if req.GetPreview() {
		// Without a token the plugin can neither create nor approve.
		response, err := s.callAct(ctx, plugin, req, ActionStart{})
		if err != nil {
			return nil, err
		}
		if response.GetDone() != nil {
			return nil, fmt.Errorf("%w: it carried out a preview", ErrPluginFailed)
		}
		return response, nil
	}

	start, err := s.StartAction(ctx, owner, req, source, actLease)
	if err != nil {
		return nil, err
	}
	switch start.Status {
	case ActionAnswered:
		return start.Response, nil
	case ActionRunning:
		return nil, ErrActionRunning
	}

	ctx = context.WithoutCancel(ctx)
	response, callErr := s.callAct(ctx, plugin, req, start)
	// A form or a wrong value is not the action's result: the person goes on.
	result := response
	if response.GetForm() != nil || response.GetInvalid() != nil {
		result = nil
	}
	finishCtx, cancel := context.WithTimeout(ctx, finishTimeout)
	defer cancel()
	final, err := s.FinishAction(finishCtx, owner, start.Token, result)
	switch {
	case err != nil:
		return nil, err
	case final != nil:
		return final, nil
	case callErr != nil:
		return nil, callErr
	}
	return response, nil
}

// Only the plugin knows whether two different choices overlap. Let it
// see earlier creates and retries for the same title before it decides.
// Only a live, uncommitted token can still add or reopen a record.
func (s *Store) waitForTitle(ctx context.Context, prior [][]byte) error {
	for delay := 20 * time.Millisecond; ; delay = min(2*delay, 500*time.Millisecond) {
		// Lock before checking expiry: a commit already holding the action
		// can finish after the lease expires.
		var busy bool
		err := s.pool.QueryRow(ctx, `
			WITH pending AS MATERIALIZED (
				SELECT lease_until FROM request_system_actions
				WHERE token_hash = ANY($1::bytea[]) AND committed_ids IS NULL
				FOR SHARE
			)
			SELECT EXISTS (SELECT 1 FROM pending WHERE lease_until > clock_timestamp())`, prior).Scan(&busy)
		if ctx.Err() != nil {
			return ErrActionRunning
		}
		if err != nil || !busy {
			return err
		}
		select {
		case <-ctx.Done():
			return ErrActionRunning
		case <-time.After(delay):
		}
	}
}

func (s *Store) callAct(ctx context.Context, plugin Plugin, req *pluginv1.RequestActionRequest, start ActionStart) (*pluginv1.RequestActionResponse, error) {
	// Waiting and the RPC share one deadline, shorter than the token lease.
	ctx, cancel := context.WithTimeout(ctx, ActTimeout)
	defer cancel()
	if len(start.prior) != 0 {
		if err := s.waitForTitle(ctx, start.prior); err != nil {
			return nil, err
		}
	}
	call := proto.CloneOf(req)
	call.ActToken = start.Token
	response, err := plugin.Act(ctx, call)
	if err == nil {
		err = contract.ValidateActionResponse(response)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPluginFailed, err)
	}
	return response, nil
}

// DeliverDue hands the plugin a batch of records whose time has come and
// reports how many. What it does not acknowledge within timeout, or loses by
// crashing, comes back later. Several servers can call it at once.
func (s *Store) DeliverDue(ctx context.Context, owner Owner, plugin Plugin, shareEmail bool, timeout time.Duration) (int, error) {
	// The claim outlives the call: a plugin that ran out of time may still be
	// at work on the record.
	due, err := s.ClaimDue(ctx, owner, dueBatch, timeout+timeout/4)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	events := make([]*pluginv1.RequestEvent, len(due))
	for i, record := range due {
		events[i] = &pluginv1.RequestEvent{
			Id: fmt.Sprintf("due:%s:%d", record.ID, record.DueAt.UnixMicro()),
			Event: &pluginv1.RequestEvent_RecordDue{RecordDue: &pluginv1.RequestRecordRef{
				Id: record.ID, Revision: record.Revision,
			}},
		}
	}
	if shareEmail {
		if err := s.addRequesterEmails(ctx, owner, events); err != nil {
			return len(due), err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := plugin.Handle(callCtx, events)
	if err != nil {
		return len(due), fmt.Errorf("handing due request records to the plugin: %w", err)
	}
	var handled []DueRecord
	for i, record := range due {
		if slices.Contains(response.GetHandledIds(), events[i].GetId()) {
			handled = append(handled, record)
		}
	}
	if len(handled) == 0 {
		return len(due), nil
	}
	return len(due), s.FinishDue(ctx, owner, handled)
}

// addRequesterEmails runs only for a plugin declaring uses_requester_email.
// Read consent again at delivery. A delayed order needs the original account's
// current address, never the approver's or an address stored in a record.
func (s *Store) addRequesterEmails(ctx context.Context, owner Owner, events []*pluginv1.RequestEvent) error {
	ids := make([]string, len(events))
	for i, event := range events {
		ids[i] = event.GetRecordDue().GetId()
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id, coalesce(u.email,'') FROM request_system_records r
 JOIN users u ON u.id=r.user_id
 JOIN request_system_settings s ON s.plugin_id=r.plugin_id AND s.capability_id=r.capability_id
 WHERE s.share_requester_email AND r.plugin_id=$1 AND r.capability_id=$2 AND r.id=ANY($3)
 AND r.approval IN ('not_needed','granted') AND r.phase IN ('waiting','working','attention')`, owner.PluginID, owner.CapabilityID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, email string
		if err := rows.Scan(&id, &email); err != nil {
			return err
		}
		if i := slices.Index(ids, id); i >= 0 {
			events[i].RequesterEmail = email
		}
	}
	return rows.Err()
}
