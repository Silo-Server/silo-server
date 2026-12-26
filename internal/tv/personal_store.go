package tv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

const personalRuleColumns = `revision, selector, ordering, seed, anchor_at, built_at`
const personalColumns = `id, name, build_state, ` + personalRuleColumns
const personalReadColumns = `id, name, CASE WHEN build_state='ready'
	AND (built_revision<>revision OR built_policy<>$4) THEN 'pending' ELSE build_state END, ` + personalRuleColumns

func scanPersonalChannel(row pgx.CollectableRow) (PersonalChannel, error) {
	var c PersonalChannel
	err := row.Scan(&c.ID, &c.Name, &c.BuildState, &c.Revision, &c.Rule.Selector, &c.Rule.Ordering,
		&c.Rule.Seed, &c.Rule.AnchorAt, &c.Rule.BuiltAt)
	c.Rule.ChannelID, c.Rule.Revision = c.ID, c.Revision
	return c, err
}

func (s *PersonalService) List(ctx context.Context, scope access.Scope) ([]PersonalChannel, error) {
	if _, err := s.repo.personalViewer(ctx, scope); err != nil {
		return nil, err
	}
	return s.repo.ownedChannels(ctx, scope)
}

// Remaining is a snapshot. The final admission decision takes the same
// counts under the server-wide creation lock.
func (s *PersonalService) Remaining(ctx context.Context, scope access.Scope) (int, error) {
	if _, err := s.repo.personalViewer(ctx, scope); err != nil {
		return 0, err
	}
	return s.repo.personalRoom(ctx, scope)
}

func (r *Repository) personalRoom(ctx context.Context, scope access.Scope) (int, error) {
	var total, owned int
	if err := r.db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE user_id=$1 AND profile_id=$2)
			FROM tv_personal_channels`, scope.UserID, scope.ProfileID).Scan(&total, &owned); err != nil {
		return 0, storeError(err)
	}
	return max(0, min(MaxPersonalServerChannels-total, MaxPersonalChannels-owned)), nil
}

func (r *Repository) ownedChannels(ctx context.Context, scope access.Scope) ([]PersonalChannel, error) {
	return queryAll(ctx, r.db, scanPersonalChannel, `
		SELECT `+personalReadColumns+` FROM tv_personal_channels WHERE user_id=$1 AND profile_id=$2
		ORDER BY created_at DESC, id LIMIT $3`, scope.UserID, scope.ProfileID, MaxPersonalChannels, personalPolicy(scope))
}

func (s *PersonalService) Get(ctx context.Context, scope access.Scope, id string) (PersonalChannel, error) {
	if _, err := s.repo.personalViewer(ctx, scope); err != nil {
		return PersonalChannel{}, err
	}
	return queryOne(ctx, s.repo.db, scanPersonalChannel, `
		SELECT `+personalReadColumns+` FROM tv_personal_channels WHERE user_id=$1 AND profile_id=$2 AND id=$3`,
		scope.UserID, scope.ProfileID, storableID(id), personalPolicy(scope))
}

// Check ownership before the revision, including for a concurrent deletion.
func (r *Repository) lockPersonal(ctx context.Context, scope access.Scope, id string, revision int64) error {
	current, err := queryOne(ctx, r.db, pgx.RowTo[int64], `
		SELECT revision FROM tv_personal_channels WHERE user_id=$1 AND profile_id=$2 AND id=$3 FOR UPDATE`,
		scope.UserID, scope.ProfileID, storableID(id))
	if err != nil {
		return err
	}
	if current != revision {
		return ErrStaleRevision
	}
	_, err = r.personalViewer(ctx, scope)
	return err
}

func personalField(prefix string, err error) error {
	var field *FieldError
	if errors.As(err, &field) {
		return &FieldError{Field: prefix + "." + field.Field, Detail: field.Detail}
	}
	return err
}

// A preview and the subsequent create use the same shuffle, even on different
// nodes. No draft or preview has to be stored.
func personalRule(draft PersonalDraft, current *Rule) (Rule, Content, error) {
	if err := authoredText("name", draft.Name, MaxChannelNameLen, false); err != nil {
		return Rule{}, Content{}, err
	}
	rule := Rule{Ordering: draft.Edit.Ordering}
	if current == nil {
		id, err := uuid.Parse(draft.RequestID)
		if err != nil || len(draft.RequestID) != 36 {
			return Rule{}, Content{}, &FieldError{Field: "request_id", Detail: "must be a UUID"}
		}
		hash := sha256.Sum256(id[:])
		rule.Seed = int64(binary.BigEndian.Uint64(hash[:8]) & uint64(MaxRuleSeed))
		rule.AnchorAt = time.Now().UTC().Truncate(time.Second)
	} else {
		rule.ChannelID, rule.Seed, rule.AnchorAt = current.ChannelID, current.Seed, current.AnchorAt
	}
	if draft.Edit.Seed != nil {
		rule.Seed = *draft.Edit.Seed
	}
	if err := ValidateRule(rule); err != nil {
		return Rule{}, Content{}, personalField("schedule_rule", err)
	}
	var input Content
	if draft.Edit.Content != nil {
		input = *draft.Edit.Content
	}
	content, err := NormalizeContent(input)
	if err != nil {
		return Rule{}, Content{}, personalField("schedule_rule", err)
	}
	if content.IsEmpty() {
		return Rule{}, Content{}, &FieldError{Field: "schedule_rule.sources", Detail: "select a source, library or filter"}
	}
	if content.Rotation != nil && !rotates(rule, content) {
		return Rule{}, Content{}, &FieldError{Field: "schedule_rule.rotation", Detail: "is for the orders shuffle and shuffle_shows"}
	}
	rule.Selector = MarshalContent(content)
	return rule, content, nil
}

// Bound interactive catalog work separately from the background worker and
// the server scheduler. A batch shares one deadline and visits one rule at a time.
func (s *PersonalService) personalWork(ctx context.Context, scope access.Scope, work func(context.Context) error) error {
	if _, err := s.repo.personalViewer(ctx, scope); err != nil {
		return err
	}
	select {
	case s.previews <- struct{}{}:
		defer func() { <-s.previews }()
	default:
		return ErrPersonalBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := work(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrPersonalBusy
	}
	return err
}

// Selection can outlive the policy used to start the request. If the
// caller's access changed, discard the result and let a new request resolve
// the current scope. The resolver uses the pool, so check before opening a
// write transaction.
func (s *PersonalService) checkPersonalPolicy(ctx context.Context, scope access.Scope) error {
	if s.resolve == nil {
		return nil // Request-only services get their resolved scope from the caller.
	}
	current, err := s.resolve(ctx, scope.UserID, scope.ProfileID)
	if err != nil {
		return err
	}
	if personalPolicy(current) != personalPolicy(scope) || current.PolicyRevision != scope.PolicyRevision {
		return ErrPersonalBusy
	}
	return nil
}

type personalRequest struct {
	id      uuid.UUID
	hash    [sha256.Size]byte
	name    string
	rule    Rule
	content Content
}

// A request id stays reserved for a day after deletion. The fingerprint
// excludes the server clock and the current definition, which can be edited.
func preparePersonal(items []PersonalDraft) ([]personalRequest, error) {
	if len(items) == 0 || len(items) > MaxPersonalBatch {
		return nil, &FieldError{Field: "items", Detail: fmt.Sprintf("must have 1 to %d entries", MaxPersonalBatch)}
	}
	requests := make([]personalRequest, len(items))
	seen := make(map[uuid.UUID]bool, len(items))
	for i, draft := range items {
		rule, content, err := personalRule(draft, nil)
		if err != nil {
			return nil, personalField(fmt.Sprintf("items[%d]", i), err)
		}
		id := uuid.MustParse(draft.RequestID)
		if seen[id] {
			return nil, &FieldError{Field: fmt.Sprintf("items[%d].request_id", i), Detail: "must be distinct"}
		}
		seen[id] = true
		raw, err := json.Marshal([]any{draft.Name, rule.Selector, rule.Ordering, rule.Seed})
		if err != nil {
			return nil, err
		}
		requests[i] = personalRequest{id: id, hash: sha256.Sum256(raw), name: draft.Name, rule: rule, content: content}
	}
	return requests, nil
}

func (r *Repository) personalRetries(ctx context.Context, scope access.Scope, requests []personalRequest) (map[uuid.UUID]string, error) {
	ids := make([]uuid.UUID, len(requests))
	hashes := make(map[uuid.UUID][]byte, len(requests))
	for i, request := range requests {
		ids[i] = request.id
		hashes[request.id] = requests[i].hash[:]
	}
	type receipt struct {
		ID          uuid.UUID
		Fingerprint []byte
		Channel     string
	}
	found, err := queryAll(ctx, r.db, pgx.RowToStructByPos[receipt], `
		SELECT request_id, fingerprint, COALESCE(channel_id,'') FROM tv_personal_requests
		WHERE user_id=$1 AND profile_id=$2 AND request_id=ANY($3::uuid[])
		  AND (deleted_at IS NULL OR deleted_at > now()-interval '24 hours')`, scope.UserID, scope.ProfileID, ids)
	if err != nil {
		return nil, err
	}
	retries := make(map[uuid.UUID]string, len(found))
	for _, row := range found {
		if row.Channel == "" || !bytes.Equal(hashes[row.ID], row.Fingerprint) {
			return nil, ErrPersonalConflict
		}
		retries[row.ID] = row.Channel
	}
	return retries, nil
}

// Create validates outside the write transaction. In particular the user
// store pager can itself need the only connection in the pool. A replay
// returns the committed channel even if its source has since disappeared.
func (s *PersonalService) Create(ctx context.Context, scope access.Scope, items []PersonalDraft, dryRun bool) ([]PersonalResult, error) {
	var results []PersonalResult
	var added []string
	err := s.personalWork(ctx, scope, func(ctx context.Context) error {
		requests, err := preparePersonal(items)
		if err != nil {
			return err
		}
		retries, err := s.repo.personalRetries(ctx, scope, requests)
		if err != nil {
			return err
		}
		var owned []PersonalChannel
		if dryRun {
			owned, err = s.repo.ownedChannels(ctx, scope)
			if err != nil {
				return err
			}
		}
		results = make([]PersonalResult, len(requests))
		for i, req := range requests {
			row := &results[i]
			row.RequestID = items[i].RequestID
			if retries[req.id] != "" && !dryRun {
				continue
			}
			files, err := s.personalCandidates(ctx, scope, req.content, req.rule.Ordering)
			if err != nil {
				return personalField(fmt.Sprintf("items[%d].schedule_rule", i), err)
			}
			if len(files) == 0 && !dryRun {
				return &FieldError{Field: fmt.Sprintf("items[%d].schedule_rule", i), Detail: "no playable titles match"}
			}
			row.Movies, row.Series = personalCounts(files)
			for _, channel := range owned {
				if strings.EqualFold(channel.Name, req.name) {
					row.ExistingChannelID = channel.ID
					break
				}
			}
		}
		if err := s.checkPersonalPolicy(ctx, scope); err != nil {
			return err
		}
		if dryRun {
			_, err = s.repo.personalViewer(ctx, scope)
			return err
		}
		return s.repo.inTx(ctx, func(tx *Repository) error {
			added, err = tx.savePersonalBatch(ctx, scope, requests, retries, results)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	if len(added) > 0 {
		s.personalChanged(ctx, scope, added...)
	}
	return results, nil
}

// Serialize just the admission decision across nodes. Only new requests
// consume capacity. Each definition is itself the durable build request.
func (r *Repository) savePersonalBatch(ctx context.Context, scope access.Scope, requests []personalRequest, prior map[uuid.UUID]string, results []PersonalResult) ([]string, error) {
	if err := exec(ctx, r.db, `SELECT pg_advisory_xact_lock(hashtextextended('tv-personal-capacity',0))`); err != nil {
		return nil, err
	}
	if _, err := r.personalViewer(ctx, scope); err != nil {
		return nil, err
	}
	if err := exec(ctx, r.db, `DELETE FROM tv_personal_requests WHERE user_id=$1 AND profile_id=$2 AND deleted_at<=now()-interval '24 hours'`, scope.UserID, scope.ProfileID); err != nil {
		return nil, err
	}
	retries, err := r.personalRetries(ctx, scope, requests)
	if err != nil {
		return nil, err
	}
	newCount := len(requests) - len(retries)
	if newCount > 0 {
		room, err := r.personalRoom(ctx, scope)
		if err != nil {
			return nil, err
		}
		if newCount > room {
			return nil, ErrPersonalCapacity
		}
	}
	// Insert the definitions and receipts in one round trip while holding
	// the capacity lock, even for a full batch. Replays keep their current
	// channel, including edits since the original create.
	var added, names, selectors, orders []string
	var seeds []int64
	var requestIDs []uuid.UUID
	var hashes [][]byte
	ids := make([]string, len(requests))
	positions := make(map[string]int, len(requests))
	for i, req := range requests {
		id := retries[req.id]
		if id == "" {
			if prior[req.id] != "" {
				return nil, ErrPersonalConflict
			}
			id = PersonalChannelPrefix + uuid.NewString()
			added = append(added, id)
			names = append(names, req.name)
			selectors = append(selectors, string(req.rule.Selector))
			orders = append(orders, string(req.rule.Ordering))
			seeds = append(seeds, req.rule.Seed)
			requestIDs = append(requestIDs, req.id)
			hashes = append(hashes, requests[i].hash[:])
		}
		ids[i], positions[id] = id, i
	}
	if len(added) > 0 {
		err := exec(ctx, r.db, `
			WITH batch AS (
				SELECT * FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::bigint[],$8::uuid[],$9::bytea[])
					AS b(id,name,selector,ordering,seed,request_id,fingerprint)
			), created AS (
				INSERT INTO tv_personal_channels(id,user_id,profile_id,name,selector,ordering,seed,anchor_at)
				SELECT id,$1,$2,name,selector::jsonb,ordering,seed,date_trunc('second',now()) FROM batch RETURNING id
			)
			INSERT INTO tv_personal_requests(user_id,profile_id,request_id,fingerprint,channel_id)
			SELECT $1,$2,request_id,fingerprint,id FROM batch JOIN created USING(id)`,
			scope.UserID, scope.ProfileID, added, names, selectors, orders, seeds, requestIDs, hashes)
		if err != nil {
			return nil, err
		}
	}
	channels, err := queryAll(ctx, r.db, scanPersonalChannel, `SELECT `+personalReadColumns+` FROM tv_personal_channels
		WHERE user_id=$1 AND profile_id=$2 AND id=ANY($3) ORDER BY id FOR SHARE`, scope.UserID, scope.ProfileID, ids, personalPolicy(scope))
	if err != nil {
		return nil, err
	}
	if len(channels) != len(requests) {
		return nil, ErrPersonalConflict
	}
	for _, channel := range channels {
		results[positions[channel.ID]].Channel = channel
	}
	return added, nil
}

func (s *PersonalService) Update(ctx context.Context, scope access.Scope, id string, revision int64, draft PersonalDraft) (PersonalChannel, error) {
	var updated PersonalChannel
	err := s.personalWork(ctx, scope, func(ctx context.Context) error {
		current, err := s.Get(ctx, scope, id)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return ErrStaleRevision
		}
		rule, content, err := personalRule(draft, &current.Rule)
		if err != nil {
			return err
		}
		files, err := s.personalCandidates(ctx, scope, content, rule.Ordering)
		if err != nil {
			return personalField("schedule_rule", err)
		}
		if len(files) == 0 {
			return &FieldError{Field: "schedule_rule", Detail: "no playable titles match"}
		}
		if err := s.checkPersonalPolicy(ctx, scope); err != nil {
			return err
		}
		return s.repo.inTx(ctx, func(tx *Repository) error {
			if err := tx.lockPersonal(ctx, scope, id, revision); err != nil {
				return err
			}
			// Freeze the edit's continuation point while holding the channel.
			// Otherwise a delayed worker could keep a program that started
			// after the edit and belongs only to the previous rule.
			updated, err = queryOne(ctx, tx.db, scanPersonalChannel, `
				WITH trimmed AS (
					DELETE FROM tv_personal_programs p USING tv_personal_channels c
					WHERE c.user_id=$1 AND c.profile_id=$2 AND c.id=$3 AND p.channel_id=c.id
						AND p.start_at>statement_timestamp()
						AND (c.selector,c.ordering,c.seed) IS DISTINCT FROM ($5::jsonb,$6::text,$7::bigint)
				)
				UPDATE tv_personal_channels SET name=$4,selector=$5,ordering=$6,seed=$7,revision=revision+1,
					build_state='pending', failures=0, built_at=NULL, refresh_at=now()
				WHERE user_id=$1 AND profile_id=$2 AND id=$3 RETURNING `+personalColumns,
				scope.UserID, scope.ProfileID, id, draft.Name, rule.Selector, rule.Ordering, rule.Seed)
			return err
		})
	})
	if err != nil {
		return PersonalChannel{}, err
	}
	s.personalChanged(ctx, scope, id)
	return updated, nil
}

func (s *PersonalService) Delete(ctx context.Context, scope access.Scope, id string, revision int64) error {
	if _, err := s.repo.personalViewer(ctx, scope); err != nil {
		return err
	}
	err := s.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockPersonal(ctx, scope, id, revision); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `UPDATE tv_personal_requests SET deleted_at=now() WHERE user_id=$1 AND profile_id=$2 AND channel_id=$3`,
			scope.UserID, scope.ProfileID, id); err != nil {
			return err
		}
		return exec(ctx, tx.db, `DELETE FROM tv_personal_channels WHERE user_id=$1 AND profile_id=$2 AND id=$3`, scope.UserID, scope.ProfileID, id)
	})
	if err == nil {
		s.events.PersonalChanged(ctx, scope.UserID, scope.ProfileID, id)
	}
	return err
}

func (s *PersonalService) personalChanged(ctx context.Context, scope access.Scope, ids ...string) {
	select {
	case s.wake <- struct{}{}:
	default:
	}
	s.events.PersonalChanged(ctx, scope.UserID, scope.ProfileID, ids...)
}
