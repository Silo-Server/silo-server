package requestsystem

import (
	"context"
	"crypto/rand"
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

	"github.com/Silo-Server/silo-server/internal/requests/conditions"
)

// ActionLifetime is how long an action's result is kept for a repeated key.
// Afterwards the key starts a new action.
const ActionLifetime = 24 * time.Hour

// keptActions is how many of a profile's latest results are kept, however
// recent the others are, so nobody can fill the table.
const keptActions = 100

var (
	// ErrActionClosed reports a token that belongs to no action of the plugin
	// still being answered: there is none, it has its answer, its time ran
	// out, or the person who took it is gone.
	ErrActionClosed = errors.New("the act token belongs to no action being answered")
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
	key            string
	origin         string
	person         Person
	source         Source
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

const actionColumns = `idempotency_key, origin, user_id, profile_id, app_key_id, poster_path, image_url, content_rating, title_facts, kind, record_id, record_revision, title_keys, fingerprint,
	lease_until > clock_timestamp(), expires_at <= clock_timestamp(), commit_digest, committed_ids, response`

const actionByKey = `plugin_id = $1 AND capability_id = $2 AND user_id = $3 AND profile_id = $4 AND idempotency_key = $5`

// tokenHash is what Silo keeps of an act token. An empty token has none.
func tokenHash(token string) []byte {
	if token == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// lockCall locks and returns the owner's action this act token belongs to, or
// ErrActionClosed.
func lockCall(ctx context.Context, tx pgx.Tx, owner Owner, token string) (*action, error) {
	return lockAction(ctx, tx, `plugin_id = $1 AND capability_id = $2 AND token_hash = $3`, owner.PluginID, owner.CapabilityID, tokenHash(token))
}

func lockAction(ctx context.Context, tx pgx.Tx, where string, args ...any) (*action, error) {
	var out action
	var kind string
	// The clock, not the transaction's start: the row may have been waited for.
	err := tx.QueryRow(ctx, `
		SELECT `+actionColumns+` FROM request_system_actions WHERE `+where+` FOR UPDATE`, args...).
		Scan(&out.key, &out.origin, &out.person.AccountID, &out.person.ProfileID, &out.source.AppKeyID, &out.source.PosterPath, &out.source.ImageURL, &out.source.ContentRating, &out.source.Facts, &kind, &out.recordID, &out.recordRevision, &out.titleKeys, &out.fingerprint,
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

// repeat is the answer for next, which was sent under the same key: the first
// one's, or nil while it has none or when it is no longer kept.
func (a *action) repeat(next *action) (*pluginv1.RequestActionResponse, error) {
	if a.expired { // the key is free again
		return nil, nil
	}
	if string(a.fingerprint) != string(next.fingerprint) || a.source.AppKeyID != next.source.AppKeyID {
		return nil, ErrKeyReused
	}
	return a.answer()
}

// Source is what Silo keeps with a request beside what the plugin writes. The
// plugin is not told.
type Source struct {
	// AppKeyID names the connected app acting for the person, "" for Silo's
	// own clients.
	AppKeyID string
	// PosterPath is the TMDB image path of a movie or series, "" for none.
	PosterPath string
	// ImageURL and ContentRating are what the plugin said when it found a title
	// of any other type.
	ImageURL      string
	ContentRating string
	// Facts are what rules match the title on, as it was when it was requested.
	Facts *conditions.Facts
	// AskedIDs are the external IDs the client named such a title by, without
	// the ones the plugin knew beside them. They are not kept.
	AskedIDs map[string]string `db:"-"`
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
	// Token goes to the plugin as act_token, for ActionRun only. It is how the
	// plugin's commit is tied to this person and action; nothing they or the
	// plugin choose is.
	Token string
	// Earlier uncommitted creates and retries for this title, by token hash.
	// Act lets them finish before the plugin decides what can be requested.
	prior [][]byte
}

// StartAction records an action before the plugin is called with it. The
// caller has verified req.Viewer and that they may take the action; the
// record is what later commits go by. The plugin may commit for the action
// until FinishAction or until lease has passed, whichever is first, so lease
// is the deadline of the Act call plus some slack. An action whose lease ran
// out without a commit runs again.
//
// A key belongs to the person who sent it: two people can use the same one.
func (s *Store) StartAction(ctx context.Context, owner Owner, req *pluginv1.RequestActionRequest, source Source, lease time.Duration) (ActionStart, error) {
	next, err := newAction(req, source)
	if err != nil {
		return ActionStart{}, err
	}
	key := req.GetIdempotencyKey()
	// On its own, so it holds no lock while the rest waits.
	if err := s.pruneActions(ctx, owner, next.person, key); err != nil {
		return ActionStart{}, err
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
	if start.Status == ActionRun && (next.kind == kindCreate || next.kind == kindRetry) {
		if err := tx.QueryRow(ctx, `
			SELECT array_agg(token_hash) FROM request_system_actions
			WHERE plugin_id = $1 AND capability_id = $2 AND kind IN ('create', 'retry')
			  AND token_hash IS NOT NULL AND token_hash <> $3 AND committed_ids IS NULL
			  AND title_keys && $4`,
			owner.PluginID, owner.CapabilityID, tokenHash(start.Token), next.titleKeys).Scan(&start.prior); err != nil {
			return ActionStart{}, fmt.Errorf("reading earlier actions for this title: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ActionStart{}, fmt.Errorf("starting a request action: %w", err)
	}
	return start, nil
}

// pruneActions bounds the table without a scheduled task: it removes expired
// actions, the one with this key first, and what the person has beyond
// keptActions.
func (s *Store) pruneActions(ctx context.Context, owner Owner, person Person, key string) error {
	if _, err := s.pool.Exec(ctx, `
		WITH old AS MATERIALIZED (
			SELECT ctid FROM request_system_actions WHERE expires_at <= now()
			ORDER BY (plugin_id = $1 AND capability_id = $2 AND user_id = $3 AND profile_id = $4 AND idempotency_key = $5) DESC, expires_at
			LIMIT 100 FOR UPDATE SKIP LOCKED
		)
		DELETE FROM request_system_actions a USING old WHERE a.ctid = old.ctid`, owner.PluginID, owner.CapabilityID, person.AccountID, person.ProfileID, key); err != nil {
		return fmt.Errorf("removing expired request actions: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM request_system_actions
		WHERE user_id = $1 AND profile_id = $2 AND lease_until <= clock_timestamp() AND expires_at <= (
			SELECT expires_at FROM request_system_actions WHERE user_id = $1 AND profile_id = $2
			ORDER BY expires_at DESC OFFSET $3 LIMIT 1)`, person.AccountID, person.ProfileID, keptActions); err != nil {
		return fmt.Errorf("removing a profile's older request actions: %w", err)
	}
	return nil
}

// Answered returns the answer a repeated action already has, or nil. Ask it
// before checking the action: carrying it out changed what the checks see, and
// a title just requested can not be requested again.
func (s *Store) Answered(ctx context.Context, owner Owner, req *pluginv1.RequestActionRequest, source Source) (*pluginv1.RequestActionResponse, error) {
	next, err := newAction(req, source)
	if err != nil {
		return nil, err
	}
	tx, err := s.pool.BeginTx(ctx, readCommitted)
	if err != nil {
		return nil, fmt.Errorf("looking for an action's answer: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	first, err := lockAction(ctx, tx, actionByKey, owner.PluginID, owner.CapabilityID, next.person.AccountID, next.person.ProfileID, req.GetIdempotencyKey())
	if errors.Is(err, ErrActionClosed) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return first.repeat(next)
}

func newAction(req *pluginv1.RequestActionRequest, source Source) (*action, error) {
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
		origin: req.GetOrigin(), recordID: req.GetRecordId(), recordRevision: req.GetRecordRevision(), source: source,
	}
	if out.kind == kindCreate {
		out.recordID, out.recordRevision, out.titleKeys = "", 0, TitleKeys(req.GetTitle())
		if len(out.titleKeys) == 0 {
			return nil, errors.New("a create names a title with an external ID")
		}
	} else if out.recordID == "" {
		return nil, ErrRecordNotFound
	}
	// Everything that makes this action a different one. The viewer's name,
	// grants and locale may change between two tries of the same one.
	same := proto.CloneOf(req)
	// Looked up, like the title's name.
	same.ActToken, same.TitleSeasons, same.TitleFacts, same.Rules = "", nil, nil, nil
	// A title's name and other IDs come from lookups that can change or fail.
	asked := source.AskedIDs
	if tmdb := same.GetTitle().GetExternalIds()["tmdb"]; tmdb != "" && LooksUp(same.GetTitle().GetMediaType()) {
		asked = map[string]string{"tmdb": tmdb}
	}
	if asked != nil && same.GetTitle() != nil {
		same.Title = &pluginv1.RequestTitle{MediaType: same.GetTitle().GetMediaType(), ExternalIds: asked}
	}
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
		// A new request made by asking again is for the same title, so it has
		// the same picture, rating and facts.
		//
		// An older client does not say which revision it showed; the current
		// one is the closest. Nobody saw a later one than there is.
		var current int64
		err := tx.QueryRow(ctx, `
			SELECT revision, title_keys, poster_path, image_url, content_rating, title_facts FROM request_system_records
			WHERE plugin_id = $1 AND capability_id = $2 AND id = $3`, owner.PluginID, owner.CapabilityID, next.recordID).
			Scan(&current, &next.titleKeys, &next.source.PosterPath, &next.source.ImageURL, &next.source.ContentRating, &next.source.Facts)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ActionStart{}, fmt.Errorf("reading the record of an action: %w", err)
		}
		if next.recordRevision <= 0 || next.recordRevision > current {
			next.recordRevision = current
		}
	}
	if next.kind == kindCreate || next.kind == kindRetry {
		// Order creates and retries on the same sorted keys as FindRecords.
		// Release the locks before waiting or calling the plugin.
		if _, err := tx.Exec(ctx, `
			SELECT pg_advisory_xact_lock(hashtextextended('request_create:' || k, 0))
			FROM unnest($1::text[]) AS k`, next.titleKeys); err != nil {
			return ActionStart{}, fmt.Errorf("locking request title: %w", err)
		}
	}
	token := rand.Text()
	tag, err := tx.Exec(ctx, `
		INSERT INTO request_system_actions (plugin_id, capability_id, idempotency_key, user_id, profile_id, kind, record_id,
			record_revision, title_keys, fingerprint, lease_until, expires_at, token_hash, app_key_id, poster_path, image_url, content_rating, title_facts, origin)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
			clock_timestamp() + make_interval(secs => $11), clock_timestamp() + make_interval(secs => $12), $13, $14, $15, $16, $17, $18, $19
		WHERE $9::text[] IS NOT NULL
		ON CONFLICT (plugin_id, capability_id, user_id, profile_id, idempotency_key) DO NOTHING`,
		owner.PluginID, owner.CapabilityID, key, next.person.AccountID, next.person.ProfileID,
		strings.ToLower(strings.TrimPrefix(next.kind.String(), actionKindPrefix)), next.recordID, next.recordRevision,
		next.titleKeys, next.fingerprint, lease.Seconds(), ActionLifetime.Seconds(), tokenHash(token), next.source.AppKeyID, next.source.PosterPath,
		next.source.ImageURL, next.source.ContentRating, next.source.Facts, next.origin)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" {
		return ActionStart{}, ErrPersonNotFound
	}
	if err != nil {
		return ActionStart{}, fmt.Errorf("recording a request action: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return ActionStart{Status: ActionRun, Token: token}, nil
	}

	// The key was used before, or the record does not exist. An action whose
	// record was deleted since still has its result.
	first, err := lockAction(ctx, tx, actionByKey,
		owner.PluginID, owner.CapabilityID, next.person.AccountID, next.person.ProfileID, key)
	if errors.Is(err, ErrActionClosed) {
		return ActionStart{}, ErrRecordNotFound
	}
	if err != nil {
		return ActionStart{}, err
	}
	response, err := first.repeat(next)
	if err != nil {
		return ActionStart{}, err
	}
	if response != nil {
		return ActionStart{Status: ActionAnswered, Response: response}, nil
	}
	if first.leased || first.expired { // expired: another call is removing it
		return ActionStart{Status: ActionRunning}, nil
	}
	// A fresh lookup on retry can supply more IDs for the same title.
	if err := first.update(ctx, tx, owner, `lease_until = clock_timestamp() + make_interval(secs => $6),
		token_hash = $7, title_keys = CASE WHEN kind = 'create' THEN $8 ELSE title_keys END`,
		lease.Seconds(), tokenHash(token), next.titleKeys); err != nil {
		return ActionStart{}, fmt.Errorf("starting a request action again: %w", err)
	}
	return ActionStart{Status: ActionRun, Token: token}, nil
}

// update changes the action's row, which the caller has locked. set numbers
// its arguments from $6.
func (a *action) update(ctx context.Context, tx pgx.Tx, owner Owner, set string, args ...any) error {
	_, err := tx.Exec(ctx, `UPDATE request_system_actions SET `+set+`
		WHERE `+actionByKey,
		append([]any{owner.PluginID, owner.CapabilityID, a.person.AccountID, a.person.ProfileID, a.key}, args...)...)
	return err
}

// FinishAction ends the call this token was made for with the plugin's response
// and returns the one to give the person: the first response their key got. The
// token stops working. Pass nil when the
// plugin failed to answer. A commit counts as a success whatever the plugin
// said afterwards, or failed to say; without one, nil leaves the action to be
// tried again.
func (s *Store) FinishAction(ctx context.Context, owner Owner, token string, response *pluginv1.RequestActionResponse) (*pluginv1.RequestActionResponse, error) {
	tx, err := s.pool.BeginTx(ctx, readCommitted)
	if err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	first, err := lockCall(ctx, tx, owner, token)
	if err != nil {
		return nil, err
	}
	if first.committedIDs != nil && response.GetDone() == nil {
		if response, err = first.answer(); err != nil {
			return nil, err
		}
	}
	var encoded []byte // NULL leaves the action to be tried again
	if response.GetResult() != nil {
		if encoded, err = proto.Marshal(response); err != nil {
			return nil, fmt.Errorf("encoding a request action's answer: %w", err)
		}
	}
	if err := first.update(ctx, tx, owner, `response = $6, token_hash = NULL, lease_until = clock_timestamp()`, encoded); err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finishing a request action: %w", err)
	}
	return response, nil
}
