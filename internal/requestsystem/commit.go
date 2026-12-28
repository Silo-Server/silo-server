package requestsystem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// commit is one CommitRequestRecords in its transaction.
type commit struct {
	store    *Store
	owner    Owner
	tx       pgx.Tx
	action   *action // nil when no person's action is being answered
	resolved map[grantKey]map[string]Grant
	changes  []*effect // empty on replay
}

// Commit applies every write or none, in one transaction. A conflict the
// plugin has to expect comes back as the response's problem. An error means
// the plugin asked for something no record can hold (*InvalidWriteError,
// ErrActionClosed, ErrActionCommitted) or that the database failed.
//
// An action gets one commit. The same commit sent again returns the records
// of the first, as they are now, so a plugin that lost the reply learns what
// was written; a different one is refused.
func (s *Store) Commit(ctx context.Context, owner Owner, req *pluginv1.CommitRequestRecordsRequest) (*pluginv1.CommitRequestRecordsResponse, error) {
	ids, err := checkWrites(req.GetWrites())
	if err != nil {
		return nil, err
	}
	canonical, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encoding request record commit: %w", err)
	}
	digest := sha256.Sum256(canonical)

	tx, err := s.pool.BeginTx(ctx, readCommitted)
	if err != nil {
		return nil, fmt.Errorf("committing request records: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c := &commit{store: s, owner: owner, tx: tx, resolved: map[grantKey]map[string]Grant{}}
	response, err := c.run(ctx, req, ids, digest[:])
	if refused, ok := errors.AsType[*problem](err); ok {
		return &pluginv1.CommitRequestRecordsResponse{Problem: refused.proto()}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing request records: %w", err)
	}
	if s.notify != nil {
		for _, change := range c.changes {
			if change.next == nil {
				continue
			}
			var before *pluginv1.RequestRecord
			if change.old != nil {
				before = change.old.RequestRecord
			}
			s.notify(ctx, before, change.next.RequestRecord)
		}
	}
	return response, nil
}

// checkWrites refuses malformed writes before any lock is taken and returns
// the record each names, "" for a create.
func checkWrites(writes []*pluginv1.RequestRecordWrite) ([]string, error) {
	if len(writes) == 0 || len(writes) > MaxWrites {
		return nil, &InvalidWriteError{0, fmt.Sprintf("a commit has 1 to %d writes", MaxWrites)}
	}
	ids := make([]string, len(writes))
	for i, write := range writes {
		var fields *pluginv1.RequestRecord
		switch write.GetWrite().(type) {
		case *pluginv1.RequestRecordWrite_Create:
			fields = write.GetCreate()
		case *pluginv1.RequestRecordWrite_Update:
			fields, ids[i] = write.GetUpdate(), write.GetUpdate().GetId()
		case *pluginv1.RequestRecordWrite_Delete:
			ids[i] = write.GetDelete().GetId()
		default:
			return nil, &InvalidWriteError{i, "the write is empty"}
		}
		if write.GetCreate() == nil {
			if ids[i] == "" {
				return nil, &InvalidWriteError{i, "the record ID is required"}
			}
			if slices.Contains(ids[:i], ids[i]) {
				return nil, &InvalidWriteError{i, "a commit writes a record once"}
			}
		}
		if write.GetDelete() == nil {
			if reason := checkFields(fields); reason != "" {
				return nil, &InvalidWriteError{i, reason}
			}
		}
	}
	return ids, nil
}

func (c *commit) run(ctx context.Context, req *pluginv1.CommitRequestRecordsRequest, ids []string, digest []byte) (*pluginv1.CommitRequestRecordsResponse, error) {
	people, err := c.people(ctx, req.GetActToken(), ids)
	if err != nil {
		return nil, err
	}
	if err := c.lockPeople(ctx, people); err != nil {
		return nil, err
	}
	if token := req.GetActToken(); token != "" {
		if c.action, err = lockCall(ctx, c.tx, c.owner, token); err != nil {
			return nil, err
		}
		if c.action.committedIDs != nil {
			return c.replay(ctx, digest)
		}
		if c.action.response != nil || !c.action.leased {
			return nil, ErrActionClosed
		}
	}
	records, err := c.lockRecords(ctx, people, ids)
	if err != nil {
		return nil, err
	}

	changes := make([]*effect, len(ids))
	for i, write := range req.GetWrites() {
		old := records[ids[i]]
		if write.GetCreate() != nil {
			changes[i], err = c.create(ctx, i, write.GetCreate())
		} else if old == nil || old.Revision != max(write.GetUpdate().GetRevision(), write.GetDelete().GetRevision()) {
			err = &problem{index: i, code: problemStale, recordID: ids[i]}
		} else if write.GetDelete() != nil {
			changes[i] = &effect{index: i, old: old}
		} else {
			changes[i], err = c.update(ctx, i, old, write.GetUpdate())
		}
		if err != nil {
			return nil, err
		}
	}
	if err := c.apply(ctx, changes); err != nil {
		return nil, err
	}

	response := &pluginv1.CommitRequestRecordsResponse{Records: make([]*pluginv1.RequestRecord, len(changes))}
	written := make([]string, len(changes))
	for i, change := range changes {
		if change.next == nil {
			// Keeps the answer in the order of the writes.
			response.Records[i] = &pluginv1.RequestRecord{Id: change.old.Id}
		} else {
			response.Records[i] = change.next.RequestRecord
		}
		written[i] = response.Records[i].GetId()
	}
	if c.action != nil {
		if err := c.action.update(ctx, c.tx, c.owner, `commit_digest = $6, committed_ids = $7`, digest, written); err != nil {
			return nil, fmt.Errorf("recording the committed action: %w", err)
		}
	}
	c.changes = changes
	return response, nil
}

// people returns, unlocked, who acts and whom the records belong to. Neither
// ever changes, so what is read here holds once their locks are taken.
func (c *commit) people(ctx context.Context, token string, ids []string) (map[Person]bool, error) {
	rows, err := c.tx.Query(ctx, `
		SELECT user_id, profile_id FROM request_system_actions
		WHERE plugin_id = $1 AND capability_id = $2 AND token_hash = $3
		UNION
		SELECT user_id, profile_id FROM request_system_records
		WHERE plugin_id = $1 AND capability_id = $2 AND id = ANY($4)`,
		c.owner.PluginID, c.owner.CapabilityID, tokenHash(token), ids)
	if err != nil {
		return nil, fmt.Errorf("reading the accounts of a commit: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Person])
	if err != nil {
		return nil, fmt.Errorf("reading the accounts of a commit: %w", err)
	}
	people := make(map[Person]bool, len(found))
	for _, person := range found {
		people[person] = true
	}
	return people, nil
}

// lockPeople takes step 1 of the package's lock order.
func (c *commit) lockPeople(ctx context.Context, people map[Person]bool) error {
	var accounts []int32
	var profileAccounts []int32
	var profiles []string
	for person := range people {
		accounts = append(accounts, int32(person.AccountID))                                                             //nolint:gosec // users.id is a 32-bit serial
		profileAccounts, profiles = append(profileAccounts, int32(person.AccountID)), append(profiles, person.ProfileID) //nolint:gosec // as above
	}
	slices.Sort(accounts)
	accounts = slices.Compact(accounts)
	if _, err := c.tx.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtext('request_system_account'), id) FROM unnest($1::int[]) AS id`, accounts); err != nil {
		return fmt.Errorf("locking the accounts of a commit: %w", err)
	}
	if _, err := c.tx.Exec(ctx, `SELECT id FROM users WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`, accounts); err != nil {
		return fmt.Errorf("locking the accounts of a commit: %w", err)
	}
	if _, err := c.tx.Exec(ctx, `
		SELECT p.id FROM user_profiles p
		JOIN unnest($1::int[], $2::text[]) AS w(user_id, id) ON w.user_id = p.user_id AND w.id = p.id
		ORDER BY p.user_id, p.id FOR KEY SHARE OF p`, profileAccounts, profiles); err != nil {
		return fmt.Errorf("locking the profiles of a commit: %w", err)
	}
	return nil
}

// lockRecords returns the owner's records among ids, locked.
func (c *commit) lockRecords(ctx context.Context, people map[Person]bool, ids []string) (map[string]*stored, error) {
	rows, err := c.tx.Query(ctx, `
		SELECT `+recordColumns+`
		FROM request_system_records r
		WHERE r.plugin_id = $1 AND r.capability_id = $2 AND r.id = ANY($3)
		ORDER BY r.id FOR UPDATE`, c.owner.PluginID, c.owner.CapabilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("locking request records: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*stored, error) { return scanRecord(row) })
	if err != nil {
		return nil, fmt.Errorf("locking request records: %w", err)
	}
	records := make(map[string]*stored, len(found))
	for _, record := range found {
		// One that appeared after people was read belongs to an account this
		// commit has not locked.
		if people[record.person] {
			records[record.Id] = record
		}
	}
	return records, nil
}

// replay answers a commit that already happened with its records as they are
// now. One deleted since is only its ID.
func (c *commit) replay(ctx context.Context, digest []byte) (*pluginv1.CommitRequestRecordsResponse, error) {
	if !bytes.Equal(c.action.commitDigest, digest) {
		return nil, ErrActionCommitted
	}
	current, err := c.store.getRecords(ctx, c.tx, c.owner, c.action.committedIDs)
	if err != nil {
		return nil, err
	}
	response := &pluginv1.CommitRequestRecordsResponse{Records: make([]*pluginv1.RequestRecord, len(c.action.committedIDs))}
	for i, id := range c.action.committedIDs {
		response.Records[i] = &pluginv1.RequestRecord{Id: id}
		if at := slices.IndexFunc(current, func(r *pluginv1.RequestRecord) bool { return r.GetId() == id }); at >= 0 {
			response.Records[i] = current[at]
		}
	}
	return response, nil
}

// apply writes the changes. What the commit gives up goes first, so a batch
// is judged by how it leaves the records, not by the order of its writes.
func (c *commit) apply(ctx context.Context, changes []*effect) error {
	var released, deleted, rekeyed []string
	for _, change := range changes {
		old, next := change.old, change.next
		switch {
		case next == nil:
			deleted = append(deleted, old.Id)
		case old != nil && next.Phase == phaseEnded && isOpen(old.Phase):
			released = append(released, old.Id)
		}
		if old != nil && !slices.Equal(old.heldKeys(), next.heldKeys()) {
			rekeyed = append(rekeyed, old.Id)
		}
	}
	if err := c.returnSlots(ctx, changes, released); err != nil {
		return err
	}
	for _, change := range changes {
		if change.old == nil {
			id, err := uuid.NewV7()
			if err != nil {
				return fmt.Errorf("naming a request record: %w", err)
			}
			change.next.Id = id.String()
		}
		if err := c.charge(ctx, change); err != nil {
			return err
		}
	}

	claims := slices.ContainsFunc(changes, func(change *effect) bool {
		return change.old == nil && len(change.next.heldKeys()) > 0
	})
	if claims || len(rekeyed) > 0 {
		if _, err := c.tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('request_system_keys:' || $1 || ':' || $2, 0))`,
			c.owner.PluginID, c.owner.CapabilityID); err != nil {
			return fmt.Errorf("locking unique keys: %w", err)
		}
		if _, err := c.tx.Exec(ctx, `DELETE FROM request_system_keys WHERE record_id = ANY($1)`, rekeyed); err != nil {
			return fmt.Errorf("releasing unique keys: %w", err)
		}
	}
	if len(deleted) > 0 {
		if _, err := c.tx.Exec(ctx, `
			WITH deleted AS (
				DELETE FROM request_system_records WHERE id = ANY($1)
				RETURNING user_id, profile_id, media_type, external_ids
			)
			INSERT INTO request_system_deleted_titles (user_id, profile_id, title_key)
			SELECT user_id, profile_id, media_type || ':tmdb:' || (external_ids->>'tmdb')
			FROM deleted WHERE media_type IN ('movie', 'series') AND external_ids->>'tmdb' IS NOT NULL
			ON CONFLICT DO NOTHING`, deleted); err != nil {
			return fmt.Errorf("deleting request records: %w", err)
		}
	}
	for _, change := range changes {
		if change.next == nil {
			continue
		}
		if err := c.write(ctx, change); err != nil {
			return err
		}
	}
	for _, change := range changes {
		if change.next != nil && (change.old == nil || slices.Contains(rekeyed, change.old.Id)) {
			if err := c.holdKeys(ctx, change, changes); err != nil {
				return err
			}
		}
	}
	return nil
}

// returnSlots gives back what ended requests took of a limit, except one the
// requester withdrew, by an action on it or by taking the title off their
// watchlist. The plugin hears of the latter through an event, which waits
// until it has dealt with it. A request made after that is not the one the
// person gave up.
func (c *commit) returnSlots(ctx context.Context, changes []*effect, released []string) error {
	if withdrawn := c.withdrawn(changes); withdrawn != "" {
		if _, err := c.tx.Exec(ctx, `UPDATE request_system_usage SET withdrawn = true WHERE record_id = $1`, withdrawn); err != nil {
			return fmt.Errorf("keeping a withdrawn request's limits: %w", err)
		}
	}
	if len(released) == 0 {
		return nil
	}
	if c.action == nil {
		if _, err := c.tx.Exec(ctx, `
			UPDATE request_system_usage u SET withdrawn = true
			FROM request_system_records r
			JOIN request_system_events e ON e.plugin_id = r.plugin_id AND e.capability_id = r.capability_id AND e.kind = 'watchlist_removed'
				AND e.created_at >= r.created_at
				AND e.subject = r.user_id || ':' || r.profile_id || ':' || md5(array_to_string(r.title_keys, E'\n'))
			WHERE u.record_id = r.id AND r.id = ANY($1)`, released); err != nil {
			return fmt.Errorf("keeping a withdrawn request's limits: %w", err)
		}
	}
	if _, err := c.tx.Exec(ctx, `DELETE FROM request_system_usage WHERE record_id = ANY($1) AND NOT withdrawn`, released); err != nil {
		return fmt.Errorf("returning request limits: %w", err)
	}
	return nil
}

// withdrawn returns the record the requester is giving up with this action, ""
// for none. A plugin may end it at once or later, after calling an outside
// service, so the first commit of a cancel already counts.
func (c *commit) withdrawn(changes []*effect) string {
	for _, change := range changes {
		if c.action == nil || change.old == nil || c.action.recordID != change.old.Id || c.action.person.AccountID != change.old.person.AccountID {
			continue
		}
		over := change.next == nil || change.next.Phase == phaseEnded
		if c.action.kind == kindCancel || over && c.action.kind != kindDecline {
			return change.old.Id
		}
	}
	return ""
}

// heldKeys are the unique keys in force for a record: none once it is over.
func (r *stored) heldKeys() []string {
	if r == nil || !isOpen(r.Phase) {
		return nil
	}
	return r.UniqueKeys
}

// charge takes a slot of every limit the change uses up, or refuses it. The
// account's lock keeps the count true until the commit is over.
func (c *commit) charge(ctx context.Context, change *effect) error {
	record := change.next
	for _, permission := range change.charge {
		grant := change.grants[permission]
		for _, scope := range []struct {
			limit   *Limit
			profile string
		}{{grant.AccountLimit, ""}, {grant.ProfileLimit, record.person.ProfileID}} {
			if scope.limit == nil {
				continue
			}
			if scope.limit.Days < 1 {
				return fmt.Errorf("the limit of request permission %s has no window", permission)
			}
			var used int
			if err := c.tx.QueryRow(ctx, `
				SELECT count(*) FROM request_system_usage
				WHERE user_id = $1 AND plugin_id = $2 AND capability_id = $3 AND media_type = $4 AND permission = $5
				  AND used_at > now() - make_interval(days => $6) AND ($7 = '' OR profile_id = $7) AND record_id <> $8`,
				record.person.AccountID, c.owner.PluginID, c.owner.CapabilityID, record.GetTitle().GetMediaType(), permission,
				scope.limit.Days, scope.profile, record.Id).Scan(&used); err != nil {
				return fmt.Errorf("counting requests: %w", err)
			}
			if used >= scope.limit.Requests {
				refused := &problem{index: change.index, code: problemLimit, permission: permission}
				if change.old != nil {
					refused.recordID = record.Id
				}
				return refused
			}
		}
		if _, err := c.tx.Exec(ctx, `
			INSERT INTO request_system_usage (record_id, permission, plugin_id, capability_id, user_id, profile_id, media_type)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (record_id, permission) DO UPDATE SET used_at = now(), withdrawn = false`,
			record.Id, permission, c.owner.PluginID, c.owner.CapabilityID, record.person.AccountID, record.person.ProfileID,
			record.GetTitle().GetMediaType()); err != nil {
			return fmt.Errorf("counting a request: %w", err)
		}
	}
	return nil
}

// write stores one record. An unchanged due_at keeps the claim of the server
// that is handing the record back to the plugin; a new one ends it.
func (c *commit) write(ctx context.Context, change *effect) error {
	record := change.next
	sealed, err := c.store.seal(c.owner, record.Id, record.GetData())
	if err != nil {
		return err
	}
	content, err := protojson.Marshal(&pluginv1.RequestRecord{Parts: record.GetParts(), Actions: record.GetActions(), Failed: record.GetFailed(), Origin: record.GetOrigin()})
	if err != nil {
		return fmt.Errorf("encoding request record content: %w", err)
	}
	var due *time.Time
	if record.GetDueAt() != nil {
		at := record.GetDueAt().AsTime()
		due = &at
	}
	var created, updated time.Time
	if change.old == nil {
		title := record.GetTitle()
		err = c.tx.QueryRow(ctx, `
			INSERT INTO request_system_records AS r (id, plugin_id, capability_id, user_id, profile_id, media_type, external_ids,
				title_keys, name, year, seasons, permissions, approval, approved_permissions, phase, started_at,
				label, detail, reason, content, unique_keys, due_at, data, app_key_id, poster_path,
				image_url, content_rating, title_facts, creator)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, CASE WHEN $16 THEN now() END,
				$17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29)
			RETURNING r.revision, r.created_at, r.updated_at`,
			record.Id, c.owner.PluginID, c.owner.CapabilityID, record.person.AccountID, record.person.ProfileID,
			title.GetMediaType(), title.GetExternalIds(), record.titleKeys, title.GetName(), title.GetYear(), record.GetSeasons(),
			record.GetPermissions(), approvalText(record.GetApproval()), record.approved, phaseText(record.GetPhase()), record.started,
			record.GetLabel(), record.GetDetail(), record.GetReason(), content, record.GetUniqueKeys(), due, sealed, c.action.source.AppKeyID, c.action.source.PosterPath,
			c.action.source.ImageURL, c.action.source.ContentRating, c.action.source.Facts, title.GetCreator()).
			Scan(&record.Revision, &created, &updated)
	} else {
		err = c.tx.QueryRow(ctx, `
			UPDATE request_system_records AS r SET
				revision = r.revision + 1, updated_at = now(), permissions = $3, approval = $4, approved_permissions = $5,
				decision_revision = $6, phase = $7, started_at = CASE WHEN $8 THEN COALESCE(r.started_at, now()) END,
				label = $9, detail = $10, reason = $11, content = $12, unique_keys = $13, due_at = $14,
				claim = CASE WHEN r.due_at IS NOT DISTINCT FROM $14 THEN r.claim END,
				claimed_until = CASE WHEN r.due_at IS NOT DISTINCT FROM $14 THEN r.claimed_until END,
				data = $15
			WHERE r.id = $1 AND r.revision = $2
			RETURNING r.revision, r.created_at, r.updated_at`,
			record.Id, change.old.Revision, record.GetPermissions(), approvalText(record.GetApproval()), record.approved,
			record.decided, phaseText(record.GetPhase()), record.started, record.GetLabel(), record.GetDetail(), record.GetReason(),
			content, record.GetUniqueKeys(), due, sealed).Scan(&record.Revision, &created, &updated)
	}
	if err != nil {
		return fmt.Errorf("writing a request record: %w", err)
	}
	record.AccountId, record.ProfileId = strconv.Itoa(record.person.AccountID), record.person.ProfileID
	record.CreatedAt, record.UpdatedAt = timestamppb.New(created), timestamppb.New(updated)
	return nil
}

// holdKeys puts the record's unique keys in force, or reports the open record
// that has one of them.
func (c *commit) holdKeys(ctx context.Context, change *effect, changes []*effect) error {
	keys := change.next.heldKeys()
	if len(keys) == 0 {
		return nil
	}
	tag, err := c.tx.Exec(ctx, `
		INSERT INTO request_system_keys (plugin_id, capability_id, unique_key, record_id)
		SELECT $1, $2, key, $4 FROM unnest($3::text[]) AS key
		ON CONFLICT (plugin_id, capability_id, unique_key) DO NOTHING`,
		c.owner.PluginID, c.owner.CapabilityID, keys, change.next.Id)
	if err != nil {
		return fmt.Errorf("holding unique keys: %w", err)
	}
	if tag.RowsAffected() == int64(len(keys)) {
		return nil
	}
	refused := &problem{index: change.index, code: problemDuplicate}
	if err := c.tx.QueryRow(ctx, `
		SELECT record_id FROM request_system_keys
		WHERE plugin_id = $1 AND capability_id = $2 AND unique_key = ANY($3) AND record_id <> $4
		ORDER BY unique_key LIMIT 1`,
		c.owner.PluginID, c.owner.CapabilityID, keys, change.next.Id).Scan(&refused.recordID); err != nil {
		return fmt.Errorf("finding the open request of a unique key: %w", err)
	}
	// A record of this commit is gone with it.
	if slices.ContainsFunc(changes, func(other *effect) bool {
		return other.old == nil && other.next.Id == refused.recordID
	}) {
		refused.recordID = ""
	}
	return refused
}
