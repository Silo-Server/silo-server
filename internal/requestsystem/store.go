package requestsystem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// ErrTooMany reports a read that asks for more than one call returns.
var ErrTooMany = errors.New("too many request records asked for in one call")

// ErrPageToken reports a page token this server did not hand out.
var ErrPageToken = errors.New("the page token is not valid")

// ManualPluginID is reserved for the in-process manual request plugin.
const ManualPluginID = "silo.requests.manual"

// Owner is the plugin capability records belong to. It comes from the
// connection a call arrives on, never from the call.
type Owner struct {
	PluginID     string
	CapabilityID string
}

// Person is the account and profile that acts or that a record belongs to.
type Person struct {
	AccountID int
	ProfileID string
}

// Store keeps request records in PostgreSQL. Its methods are safe to call
// from several servers at once.
type Store struct {
	pool      *pgxpool.Pool
	cipher    *secret.Cipher
	grants    GrantResolver
	inLibrary InLibrary
	notify    func(context.Context, *pluginv1.RequestRecord, *pluginv1.RequestRecord)
}

// InLibrary reports, in the transaction it is given, whether the library has
// the title, or these seasons of it.
type InLibrary func(ctx context.Context, tx pgx.Tx, title *pluginv1.RequestTitle, seasons []int32) (bool, error)

// UseLibrary lets a request nobody approved yet be done once the library has
// what it asked for. Call it before the store is used.
func (s *Store) UseLibrary(has InLibrary) { s.inLibrary = has }

// UseNotifications registers a callback for newly committed records and
// updates. Call it before the store is used. A replay posts nothing.
func (s *Store) UseNotifications(post func(ctx context.Context, before, after *pluginv1.RequestRecord)) {
	s.notify = post
}

// NewStore creates the store. The cipher is required: a plugin's private data
// is never written in plaintext.
func NewStore(pool *pgxpool.Pool, cipher *secret.Cipher, grants GrantResolver) *Store {
	return &Store{pool: pool, cipher: cipher, grants: grants}
}

// readCommitted is stated rather than inherited: each statement after a lock
// must see what the previous holder committed.
var readCommitted = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// openPhases is, in SQL over r, a record that still blocks another.
const openPhases = `r.phase IN ('waiting', 'working', 'attention')`

func isOpen(phase pluginv1.RequestPhase) bool {
	return phase == phaseWaiting || phase == phaseWorking || phase == phaseAttention
}

const (
	phasePrefix    = "REQUEST_PHASE_"
	approvalPrefix = "REQUEST_APPROVAL_"
)

func phaseText(phase pluginv1.RequestPhase) string {
	return strings.ToLower(strings.TrimPrefix(phase.String(), phasePrefix))
}

func approvalText(approval pluginv1.RequestApproval) string {
	return strings.ToLower(strings.TrimPrefix(approval.String(), approvalPrefix))
}

// stored is a record with the columns only Silo sees.
type stored struct {
	*pluginv1.RequestRecord
	person    Person
	titleKeys []string
	approved  []string // approved_permissions
	decided   int64    // decision_revision
	started   bool
}

const recordColumns = `r.id, r.revision, r.user_id, r.profile_id, r.media_type, r.external_ids, r.title_keys, r.name, r.creator, r.year,
	r.seasons, r.permissions, r.approval, r.approved_permissions, r.decision_revision, r.phase, r.started_at IS NOT NULL,
	r.label, r.detail, r.reason, r.content, r.unique_keys, r.due_at, r.created_at, r.updated_at`

// scanRecord reads recordColumns, and after them the columns in extra.
func scanRecord(row pgx.Row, extra ...any) (*stored, error) {
	out := &stored{RequestRecord: &pluginv1.RequestRecord{}}
	title := &pluginv1.RequestTitle{}
	var approval, phase string
	var content []byte
	var due *time.Time
	var created, updated time.Time
	if err := row.Scan(append([]any{&out.Id, &out.Revision, &out.person.AccountID, &out.person.ProfileID,
		&title.MediaType, &title.ExternalIds, &out.titleKeys, &title.Name, &title.Creator, &title.Year,
		&out.Seasons, &out.Permissions, &approval, &out.approved, &out.decided, &phase, &out.started,
		&out.Label, &out.Detail, &out.Reason, &content, &out.UniqueKeys, &due, &created, &updated}, extra...)...); err != nil {
		return nil, err
	}
	var lists pluginv1.RequestRecord
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(content, &lists); err != nil {
		return nil, fmt.Errorf("request record %s content: %w", out.Id, err)
	}
	out.Parts, out.Actions = lists.GetParts(), lists.GetActions()
	out.Failed, out.Origin = lists.GetFailed(), lists.GetOrigin()
	out.Title = title
	out.AccountId, out.ProfileId = strconv.Itoa(out.person.AccountID), out.person.ProfileID
	out.Approval = pluginv1.RequestApproval(pluginv1.RequestApproval_value[approvalPrefix+strings.ToUpper(approval)])
	out.Phase = pluginv1.RequestPhase(pluginv1.RequestPhase_value[phasePrefix+strings.ToUpper(phase)])
	out.CreatedAt, out.UpdatedAt = timestamppb.New(created), timestamppb.New(updated)
	if due != nil {
		out.DueAt = timestamppb.New(*due)
	}
	return out, nil
}

// dataAAD binds private data to its record and to the plugin that wrote it.
// It names nothing an uninstall or a restore changes.
func dataAAD(owner Owner, id string) string {
	return secret.RowAAD("request_system_records", "data", owner.PluginID+":"+owner.CapabilityID+":"+id)
}

func (s *Store) seal(owner Owner, id string, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return []byte{}, nil
	}
	if s.cipher == nil {
		return nil, errors.New("request records require the server data cipher")
	}
	sealed, err := s.cipher.Encrypt(string(data), dataAAD(owner, id))
	if err != nil {
		return nil, fmt.Errorf("encrypting request record data: %w", err)
	}
	return []byte(sealed), nil
}

// open fails rather than hand back a record without its data: a plugin that
// lost the note of an order it placed would place it again.
func (s *Store) open(owner Owner, id string, sealed []byte) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, nil
	}
	if s.cipher == nil {
		return nil, errors.New("request records require the server data cipher")
	}
	data, err := s.cipher.Decrypt(string(sealed), dataAAD(owner, id))
	if err != nil {
		return nil, fmt.Errorf("decrypting data of request record %s: %w", id, err)
	}
	return []byte(data), nil
}

// GetRecords returns the owner's records with these IDs and their private
// data, in the order asked. IDs it does not have are left out.
func (s *Store) GetRecords(ctx context.Context, owner Owner, ids []string) ([]*pluginv1.RequestRecord, error) {
	if len(ids) > MaxRecordIDs {
		return nil, ErrTooMany
	}
	return s.getRecords(ctx, s.pool, owner, ids)
}

func (s *Store) getRecords(ctx context.Context, db querier, owner Owner, ids []string) ([]*pluginv1.RequestRecord, error) {
	return s.withData(ctx, db, owner, `
		SELECT `+recordColumns+`, r.data
		FROM request_system_records r
		WHERE r.plugin_id = $1 AND r.capability_id = $2 AND r.id = ANY($3)
		ORDER BY array_position($3, r.id)`, owner.PluginID, owner.CapabilityID, ids)
}

// FindRecords returns the owner's records for a title or a unique key with
// their private data, newest first, and the token of the next page, empty on
// the last.
func (s *Store) FindRecords(ctx context.Context, owner Owner, req *pluginv1.FindRequestRecordsRequest) ([]*pluginv1.RequestRecord, string, error) {
	column, keys := "r.title_keys", TitleKeys(req.GetTitle())
	if key := req.GetUniqueKey(); key != "" {
		column, keys = "r.unique_keys", []string{key}
	}
	if len(keys) == 0 {
		return nil, "", nil
	}
	match := &matching{}
	match.add(column+" && ?", keys)
	return s.ownPage(ctx, owner, match, req.GetOpenOnly(), req.GetPageToken())
}

// OwnRecords returns a page of all the owner's records with their private
// data, newest first, and the token of the next page, empty on the last.
func (s *Store) OwnRecords(ctx context.Context, owner Owner, req *pluginv1.ListRequestRecordsRequest) ([]*pluginv1.RequestRecord, string, error) {
	return s.ownPage(ctx, owner, &matching{}, req.GetOpenOnly(), req.GetPageToken())
}

// ownPage reads a page of the owner's records that match, for the plugin.
func (s *Store) ownPage(ctx context.Context, owner Owner, match *matching, openOnly bool, token string) ([]*pluginv1.RequestRecord, string, error) {
	match.add("r.plugin_id = ? AND r.capability_id = ?", owner.PluginID, owner.CapabilityID)
	if openOnly {
		match.add(openPhases)
	}
	if token != "" {
		after, err := parsePageToken(token)
		if err != nil {
			return nil, "", err
		}
		match.add("(r.created_at, r.id) < (?, ?)", after.CreatedAt, after.ID)
	}
	records, err := s.withData(ctx, s.pool, owner, `
		SELECT `+recordColumns+`, r.data
		FROM request_system_records r
		WHERE `+strings.Join(match.where, " AND ")+`
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT `+strconv.Itoa(maxFound+1), match.args...)
	if err != nil || len(records) <= maxFound {
		return records, "", err
	}
	last := records[maxFound-1]
	return records[:maxFound], Cursor{CreatedAt: last.GetCreatedAt().AsTime(), ID: last.GetId()}.pageToken(), nil
}

// querier is the pool, or the transaction of a caller that has one: waiting
// for a second connection while holding one can exhaust the pool.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (s *Store) withData(ctx context.Context, db querier, owner Owner, query string, args ...any) ([]*pluginv1.RequestRecord, error) {
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading request records: %w", err)
	}
	records, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*pluginv1.RequestRecord, error) {
		var sealed []byte
		record, err := scanRecord(row, &sealed)
		if err != nil {
			return nil, err
		}
		record.Data, err = s.open(owner, record.Id, sealed)
		return record.RequestRecord, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading request records: %w", err)
	}
	return records, nil
}

const (
	// MaxTitles is how many titles TitleRecords answers in one query.
	MaxTitles = 100
	// recordsPerTitle bounds what one much-requested title adds to it.
	recordsPerTitle = 20
	// MaxPage is the largest page ListRecords returns.
	MaxPage = 200
)

// TitleRecords returns, for each title in order, the owner's records for it:
// open ones first, then newest first, at most 20. It reads no private data.
func (s *Store) TitleRecords(ctx context.Context, owner Owner, titles []*pluginv1.RequestTitle) ([][]*pluginv1.RequestRecord, error) {
	if len(titles) > MaxTitles {
		return nil, ErrTooMany
	}
	var indexes []int32
	var keys []string
	for i, title := range titles {
		for _, key := range TitleKeys(title) {
			indexes, keys = append(indexes, int32(i)), append(keys, key)
		}
	}
	out := make([][]*pluginv1.RequestRecord, len(titles))
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+recordColumns+`, w.title
		FROM (
			SELECT k.title, array_agg(k.key) AS keys FROM unnest($3::int[], $4::text[]) AS k(title, key) GROUP BY k.title
		) w CROSS JOIN LATERAL (
			SELECT r.* FROM request_system_records r
			WHERE r.plugin_id = $1 AND r.capability_id = $2 AND r.title_keys && w.keys
			ORDER BY `+openPhases+` DESC, r.created_at DESC, r.id DESC
			LIMIT $5
		) r
		ORDER BY w.title, `+openPhases+` DESC, r.created_at DESC, r.id DESC`,
		owner.PluginID, owner.CapabilityID, indexes, keys, recordsPerTitle)
	if err != nil {
		return nil, fmt.Errorf("reading request records by title: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var title int32
		record, err := scanRecord(rows, &title)
		if err != nil {
			return nil, fmt.Errorf("reading request records by title: %w", err)
		}
		out[title] = append(out[title], record.RequestRecord)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading request records by title: %w", err)
	}
	return out, nil
}

// AskedFor returns which of these title keys the person ever had a request
// for, whichever plugin keeps it and whatever became of it.
func (s *Store) AskedFor(ctx context.Context, person Person, keys []string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT key FROM request_system_records r, unnest(r.title_keys) AS key
		WHERE r.user_id = $1 AND r.profile_id = $2 AND r.title_keys && $3 AND key = ANY($3)
		UNION
		SELECT title_key FROM request_system_deleted_titles
		WHERE user_id = $1 AND profile_id = $2 AND title_key = ANY($3)`, person.AccountID, person.ProfileID, keys)
	if err != nil {
		return nil, fmt.Errorf("reading what a person asked for: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading what a person asked for: %w", err)
	}
	out := make(map[string]bool, len(found))
	for _, key := range found {
		out[key] = true
	}
	return out, nil
}

// Sources returns what Silo keeps with these records, by ID.
func (s *Store) Sources(ctx context.Context, owner Owner, ids []string) (map[string]Source, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, app_key_id, poster_path, image_url, content_rating, title_facts FROM request_system_records
		WHERE plugin_id = $1 AND capability_id = $2 AND id = ANY($3)`, owner.PluginID, owner.CapabilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the sources of requests: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID string
		Source
	}])
	if err != nil {
		return nil, fmt.Errorf("reading the sources of requests: %w", err)
	}
	out := make(map[string]Source, len(found))
	for _, row := range found {
		out[row.ID] = row.Source
	}
	return out, nil
}

// ListFilter narrows ListRecords. Zero fields do not filter.
type ListFilter struct {
	AccountID int
	ProfileID string // of AccountID
	// AppKeyID keeps what one connected app made.
	AppKeyID string
	Approval pluginv1.RequestApproval
	Phase    pluginv1.RequestPhase
	// MediaTypes keeps records of these types; nil keeps all.
	MediaTypes []string
	// OpenOnly leaves out done, ended and removed records. A request that was
	// canceled while it waited for approval still says pending, so a list of
	// what needs an approver sets both.
	OpenOnly bool
}

// Cursor is a position in a list: the last record already returned. A record
// keeps its position for life, so changes to a list being read neither repeat
// nor skip a record.
type Cursor struct {
	CreatedAt time.Time
	ID        string
}

// pageToken is the cursor as plugins get it.
func (c Cursor) pageToken() string {
	return strconv.FormatInt(c.CreatedAt.UnixMicro(), 10) + "." + c.ID
}

func parsePageToken(token string) (Cursor, error) {
	created, id, _ := strings.Cut(token, ".")
	micros, err := strconv.ParseInt(created, 10, 64)
	if err != nil || id == "" {
		return Cursor{}, ErrPageToken
	}
	return Cursor{CreatedAt: time.UnixMicro(micros), ID: id}, nil
}

// matching is a WHERE over request_system_records r.
type matching struct {
	where []string
	args  []any
}

func (m *matching) add(condition string, values ...any) {
	for _, value := range values {
		m.args = append(m.args, value)
		condition = strings.Replace(condition, "?", "$"+strconv.Itoa(len(m.args)), 1)
	}
	m.where = append(m.where, condition)
}

func (filter ListFilter) of(owner Owner) (*matching, error) {
	if filter.ProfileID != "" && filter.AccountID == 0 {
		return nil, errors.New("a profile filter needs its account")
	}
	out := &matching{}
	add := out.add
	add("r.plugin_id = ? AND r.capability_id = ?", owner.PluginID, owner.CapabilityID)
	if filter.AccountID != 0 {
		add("r.user_id = ?", filter.AccountID)
	}
	if filter.ProfileID != "" {
		add("r.profile_id = ?", filter.ProfileID)
	}
	if filter.Approval != approvalUnset {
		add("r.approval = ?", approvalText(filter.Approval))
	}
	if filter.Phase != phaseUnset {
		add("r.phase = ?", phaseText(filter.Phase))
	}
	if filter.AppKeyID != "" {
		add("r.app_key_id = ?", filter.AppKeyID)
	}
	if filter.MediaTypes != nil {
		add("r.media_type = ANY(?)", filter.MediaTypes)
	}
	if filter.OpenOnly {
		add(openPhases)
	}
	return out, nil
}

// CountRecords returns how many of the owner's records match.
func (s *Store) CountRecords(ctx context.Context, owner Owner, filter ListFilter) (int, error) {
	match, err := filter.of(owner)
	if err != nil {
		return 0, err
	}
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM request_system_records r WHERE `+strings.Join(match.where, " AND "), match.args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting request records: %w", err)
	}
	return count, nil
}

// ListRecords returns the owner's records, newest first, after the cursor,
// and the cursor of the next page, nil on the last. It reads no private data.
func (s *Store) ListRecords(ctx context.Context, owner Owner, filter ListFilter, after *Cursor, limit int) ([]*pluginv1.RequestRecord, *Cursor, error) {
	if limit < 1 || limit > MaxPage {
		return nil, nil, ErrTooMany
	}
	match, err := filter.of(owner)
	if err != nil {
		return nil, nil, err
	}
	if after != nil {
		match.add("(r.created_at, r.id) < (?, ?)", after.CreatedAt, after.ID)
	}
	args := append(match.args, limit+1)
	rows, err := s.pool.Query(ctx, `
		SELECT `+recordColumns+`
		FROM request_system_records r
		WHERE `+strings.Join(match.where, " AND ")+`
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("listing request records: %w", err)
	}
	records, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*pluginv1.RequestRecord, error) {
		record, err := scanRecord(row)
		if err != nil {
			return nil, err
		}
		return record.RequestRecord, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("listing request records: %w", err)
	}
	if len(records) <= limit {
		return records, nil, nil
	}
	records = slices.Delete(records, limit, len(records))
	last := records[limit-1]
	return records, &Cursor{CreatedAt: last.GetCreatedAt().AsTime(), ID: last.GetId()}, nil
}
