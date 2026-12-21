package requestsystem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// ActionLifetime is how long an action's result is kept for a repeated key.
// Afterwards the key starts a new action.
const ActionLifetime = 24 * time.Hour

var (
	// ErrActionClosed reports a commit for a key that names no action of the
	// plugin still being answered: there is none, it has its answer, its
	// time ran out, or the person who took it is gone.
	ErrActionClosed = errors.New("the idempotency key names no action being answered")
	// ErrActionCommitted reports a second, different commit for one action.
	ErrActionCommitted = errors.New("the action already has its commit")
	// ErrKeyReused reports an idempotency key used for a different action.
	ErrKeyReused = errors.New("the idempotency key was used for a different action")
	// ErrRecordNotFound reports an action on a record the plugin does not have.
	ErrRecordNotFound = errors.New("request record not found")
	// ErrPersonNotFound reports an action by an account or profile that is gone.
	ErrPersonNotFound = errors.New("the acting account or profile does not exist")
)

// action is a person's action as Silo recorded it before calling the plugin.
type action struct {
	person         Person
	kind           pluginv1.RequestActionKind
	recordID       string
	recordRevision int64
	titleKeys      []string
	fingerprint    []byte
	leased         bool // one server may still be answering it
	expired        bool // past its lifetime
	commitDigest   []byte
	committedIDs   []string // nil until it committed
	response       []byte   // nil until it was answered
}

const actionKindPrefix = "REQUEST_ACTION_KIND_"

// lockAction locks and returns the owner's action with this key, or
// ErrActionClosed.
func lockAction(ctx context.Context, tx pgx.Tx, owner Owner, key string) (*action, error) {
	var out action
	var kind string
	// The clock, not the transaction's start: the row may have been waited for.
	err := tx.QueryRow(ctx, `
		SELECT user_id, profile_id, kind, record_id, record_revision, title_keys, fingerprint,
			lease_until > clock_timestamp(), expires_at <= clock_timestamp(), commit_digest, committed_ids, response
		FROM request_system_actions
		WHERE plugin_id = $1 AND capability_id = $2 AND idempotency_key = $3
		FOR UPDATE`, owner.PluginID, owner.CapabilityID, key).
		Scan(&out.person.AccountID, &out.person.ProfileID, &kind, &out.recordID, &out.recordRevision, &out.titleKeys, &out.fingerprint,
			&out.leased, &out.expired, &out.commitDigest, &out.committedIDs, &out.response)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrActionClosed
	}
	if err != nil {
		return nil, fmt.Errorf("locking a request action: %w", err)
	}
	out.kind = pluginv1.RequestActionKind(pluginv1.RequestActionKind_value[actionKindPrefix+strings.ToUpper(kind)])
	return &out, nil
}

// answer is the action's result: the response it got, or, when the server
// that was to answer it never did, what the plugin committed. nil is neither.
func (a *action) answer() (*pluginv1.RequestActionResponse, error) {
	if a.response != nil {
		var response pluginv1.RequestActionResponse
		if err := proto.Unmarshal(a.response, &response); err != nil {
			return nil, fmt.Errorf("reading a request action's answer: %w", err)
		}
		return &response, nil
	}
	if a.committedIDs != nil {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{
			Done: &pluginv1.RequestDone{RecordIds: a.committedIDs},
		}}, nil
	}
	return nil, nil
}

// ActionStatus says what a caller of StartAction does next.
type ActionStatus int

const (
	// ActionRun: call the plugin, then FinishAction.
	ActionRun ActionStatus = iota + 1
	// ActionRunning: another call is answering this key. Try again later.
	ActionRunning
	// ActionAnswered: return Response and do not call the plugin.
	ActionAnswered
)

// ActionStart is the outcome of StartAction.
type ActionStart struct {
	Status   ActionStatus
	Response *pluginv1.RequestActionResponse
}

// StartAction records an action before the plugin is called with it. The
// caller has verified req.Viewer and that they may take the action; the
// record is what later commits go by. The plugin may commit for the action
// until FinishAction or until lease has passed, whichever is first, so lease
// is the deadline of the Act call plus some slack. An action whose lease ran
// out without a commit runs again.
//
// Two people can send the same key. The caller makes the key it passes here,
// and to the plugin, unique to the person.
func (s *Store) StartAction(ctx context.Context, owner Owner, req *pluginv1.RequestActionRequest, lease time.Duration) (ActionStart, error) {
	next, err := newAction(req)
	if err != nil {
		return ActionStart{}, err
	}
	key := req.GetIdempotencyKey()
	// Bounds the table without a scheduled task, this key first. On its own,
	// so it holds no lock while the rest waits.
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM request_system_actions a USING (
			SELECT ctid FROM request_system_actions WHERE expires_at <= now()
			ORDER BY (plugin_id = $1 AND capability_id = $2 AND idempotency_key = $3) DESC, expires_at
			LIMIT 100 FOR UPDATE SKIP LOCKED
		) old WHERE a.ctid = old.ctid`, owner.PluginID, owner.CapabilityID, key); err != nil {
		return ActionStart{}, fmt.Errorf("removing expired request actions: %w", err)
	}

	tx, err := s.pool.BeginTx(ctx, readCommitted)
	if err != nil {
		return ActionStart{}, fmt.Errorf("starting a request action: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	start, err := startAction(ctx, tx, owner, key, next, lease)
	if err != nil {
		return ActionStart{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ActionStart{}, fmt.Errorf("starting a request action: %w", err)
	}
	return start, nil
}

func newAction(req *pluginv1.RequestActionRequest) (*action, error) {
	account, err := strconv.Atoi(req.GetViewer().GetAccountId())
	if err != nil || account <= 0 || req.GetViewer().GetProfileId() == "" {
		return nil, ErrPersonNotFound
	}
	if !validKey(req.GetIdempotencyKey()) {
		return nil, fmt.Errorf("an idempotency key of 1 to %d bytes is required", maxKeyBytes)
	}
	if req.GetPreview() {
		return nil, errors.New("a preview writes nothing and has no result to keep")
	}
	if _, known := pluginv1.RequestActionKind_name[int32(req.GetKind())]; !known || req.GetKind() == 0 {
		return nil, errors.New("the action kind is required")
	}
	out := &action{
		person: Person{AccountID: account, ProfileID: req.GetViewer().GetProfileId()}, kind: req.GetKind(),
		recordID: req.GetRecordId(), recordRevision: req.GetRecordRevision(),
	}
	if out.kind == kindCreate {
		out.recordID, out.recordRevision, out.titleKeys = "", 0, titleKeys(req.GetTitle())
		if len(out.titleKeys) == 0 {
			return nil, errors.New("a create names a title with an external ID")
		}
	} else if out.recordID == "" {
		return nil, ErrRecordNotFound
	}
	// Everything that makes this action a different one. The viewer's name,
	// grants and locale may change between two tries of the same one.
	same := proto.CloneOf(req)
	same.Viewer = &pluginv1.RequestViewer{AccountId: req.GetViewer().GetAccountId(), ProfileId: req.GetViewer().GetProfileId()}
	canonical, err := proto.MarshalOptions{Deterministic: true}.Marshal(same)
	if err != nil {
		return nil, fmt.Errorf("encoding a request action: %w", err)
	}
	sum := sha256.Sum256(canonical)
	out.fingerprint = sum[:]
	return out, nil
}

func startAction(ctx context.Context, tx pgx.Tx, owner Owner, key string, next *action, lease time.Duration) (ActionStart, error) {
	if next.kind != kindCreate {
		// An older client does not say which revision it showed; the current
		// one is the closest. Nobody saw a later one than there is.
		var current int64
		err := tx.QueryRow(ctx, `
			SELECT revision, title_keys FROM request_system_records WHERE plugin_id = $1 AND capability_id = $2 AND id = $3`,
			owner.PluginID, owner.CapabilityID, next.recordID).Scan(&current, &next.titleKeys)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ActionStart{}, fmt.Errorf("reading the record of an action: %w", err)
		}
		if next.recordRevision <= 0 || next.recordRevision > current {
			next.recordRevision = current
		}
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO request_system_actions (plugin_id, capability_id, idempotency_key, user_id, profile_id, kind, record_id,
			record_revision, title_keys, fingerprint, lease_until, expires_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
			clock_timestamp() + make_interval(secs => $11), clock_timestamp() + make_interval(secs => $12)
		WHERE $9::text[] IS NOT NULL
		ON CONFLICT (plugin_id, capability_id, idempotency_key) DO NOTHING`,
		owner.PluginID, owner.CapabilityID, key, next.person.AccountID, next.person.ProfileID,
		strings.ToLower(strings.TrimPrefix(next.kind.String(), actionKindPrefix)), next.recordID, next.recordRevision,
		next.titleKeys, next.fingerprint, lease.Seconds(), ActionLifetime.Seconds())
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" {
		return ActionStart{}, ErrPersonNotFound
	}
	if err != nil {
		return ActionStart{}, fmt.Errorf("recording a request action: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return ActionStart{Status: ActionRun}, nil
	}

	// The key was used before, or the record does not exist. An action whose
	// record was deleted since still has its result.
	first, err := lockAction(ctx, tx, owner, key)
	if errors.Is(err, ErrActionClosed) {
		return ActionStart{}, ErrRecordNotFound
	}
	if err != nil {
		return ActionStart{}, err
	}
	if string(first.fingerprint) != string(next.fingerprint) {
		return ActionStart{}, ErrKeyReused
	}
	response, err := first.answer()
	if err != nil {
		return ActionStart{}, err
	}
	if response != nil && !first.expired {
		return ActionStart{Status: ActionAnswered, Response: response}, nil
	}
	if first.leased || first.expired { // expired: another call is removing it
		return ActionStart{Status: ActionRunning}, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE request_system_actions SET lease_until = clock_timestamp() + make_interval(secs => $4)
		WHERE plugin_id = $1 AND capability_id = $2 AND idempotency_key = $3`,
		owner.PluginID, owner.CapabilityID, key, lease.Seconds()); err != nil {
		return ActionStart{}, fmt.Errorf("starting a request action again: %w", err)
	}
	return ActionStart{Status: ActionRun}, nil
}

// FinishAction ends an action with the plugin's response and returns the one
// to give the person: the first response this key got. Pass nil when the
// plugin failed to answer. A commit counts as a success whatever the plugin
// said afterwards, or failed to say; without one, nil leaves the action to be
// tried again.
func (s *Store) FinishAction(ctx context.Context, owner Owner, key string, response *pluginv1.RequestActionResponse) (*pluginv1.RequestActionResponse, error) {
	tx, err := s.pool.BeginTx(ctx, readCommitted)
	if err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	first, err := lockAction(ctx, tx, owner, key)
	if err != nil {
		return nil, err
	}
	if first.response != nil || first.committedIDs != nil && response.GetDone() == nil {
		if response, err = first.answer(); err != nil {
			return nil, err
		}
	}
	if first.response != nil || response.GetResult() == nil {
		return response, nil
	}
	encoded, err := proto.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("encoding a request action's answer: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE request_system_actions SET response = $4
		WHERE plugin_id = $1 AND capability_id = $2 AND idempotency_key = $3`,
		owner.PluginID, owner.CapabilityID, key, encoded); err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	return response, nil
}
