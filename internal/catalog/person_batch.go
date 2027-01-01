package catalog

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
)

// batchPersonNameLockTimeout bounds the transaction that creates a batch's
// people who have no TMDB or IMDb id, which holds one advisory lock per name.
// The pool sets no lock_timeout, so this bounds every caller.
const batchPersonNameLockTimeout = 30 * time.Second

const personIdentityColumns = "id, name, tmdb_id, imdb_id, tvdb_id, plex_guid"

func scanPersonIdentity(row pgx.CollectableRow) (models.Person, error) {
	var p models.Person
	err := row.Scan(&p.ID, &p.Name, &p.TmdbID, &p.ImdbID, &p.TvdbID, &p.PlexGUID)
	return p, err
}

// queryPersonIdentities runs a query selecting personIdentityColumns.
func queryPersonIdentities(ctx context.Context, q rowQuerier, query string, args ...any) ([]models.Person, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanPersonIdentity)
}

// personBatch is one BatchFindOrCreate call: its distinct credits and the
// stored person each has resolved to.
type personBatch struct {
	people []models.Person // distinct credits
	index  []int           // input position to people; -1 for a credit that came with its person's id
	ids    []int64         // the person each distinct credit resolved to, 0 while unresolved

	stored map[int64]models.Person  // rows as read
	known  map[int64]*models.Person // rows plus what this batch's credits add to them
	fills  []personEnrichment       // one per stored row
	fillAt map[int64]int            // row id to its position in fills

	unheld map[externalID]bool // ids a lookup found nobody holding
}

// externalID is a value of one of the uniquely indexed id columns.
type externalID struct{ column, value string }

// pendingPersonInsert is a person the batch is about to create, under the id it
// will take, and the distinct credits that resolve to them.
type pendingPersonInsert struct {
	person  models.Person
	credits []int
}

// creditOrder lists the input positions, credits with a TMDB id first and then
// those with the most ids. A credit naming two ids is so matched before the
// ones naming either, and the order of the input does not decide who is one
// person.
func creditOrder(input []models.Person) []int {
	rank := func(p models.Person) int {
		n := 0
		for _, id := range []string{p.TmdbID, p.ImdbID, p.TvdbID, p.PlexGUID} {
			if id != "" {
				n++
			}
		}
		if p.TmdbID != "" {
			n += 4
		}
		return n
	}
	order := make([]int, len(input))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(rank(input[b]), rank(input[a])) })
	return order
}

// newPersonBatch deduplicates input. A credit that already carries its
// person's id, such as a kept or locked stored credit, stays on that person and
// takes no part in matching.
func newPersonBatch(input []models.Person) *personBatch {
	type dedupKey struct{ tmdb, imdb, tvdb, plex, name string }
	b := &personBatch{
		index:  make([]int, len(input)),
		stored: map[int64]models.Person{},
		known:  map[int64]*models.Person{},
		fillAt: map[int64]int{},
		unheld: map[externalID]bool{},
	}
	seen := make(map[dedupKey]int)
	for _, i := range creditOrder(input) {
		p := input[i]
		if p.ID > 0 {
			b.index[i] = -1
			continue
		}
		// The name is not trimmed, matching the LOWER(name) index.
		key := dedupKey{p.TmdbID, p.ImdbID, p.TvdbID, p.PlexGUID, strings.ToLower(p.Name)}
		u, ok := seen[key]
		if !ok {
			u = len(b.people)
			seen[key] = u
			b.people = append(b.people, p)
		}
		b.index[i] = u
	}
	b.ids = make([]int64, len(b.people))
	return b
}

// candidate returns a stored row as the batch knows it.
func (b *personBatch) candidate(row models.Person) *models.Person {
	if known := b.known[row.ID]; known != nil {
		return known
	}
	b.stored[row.ID] = row
	known := row
	b.known[row.ID] = &known
	return &known
}

// resolve records that distinct credit u, as credit describes it, is the stored
// person row. One row gets one fill, because an UPDATE that joins a row twice
// applies only one of the joins.
func (b *personBatch) resolve(u int, row, credit models.Person) {
	mergePersonFields(b.candidate(row), credit)
	b.ids[u] = row.ID
	if i, ok := b.fillAt[row.ID]; ok {
		mergePersonFields(&b.fills[i].incoming, credit)
		return
	}
	b.fillAt[row.ID] = len(b.fills)
	b.fills = append(b.fills, personEnrichment{stored: b.stored[row.ID], incoming: credit})
}

// matchBatchByID resolves the credits that name a stored tmdb_id or imdb_id,
// unless the person holding it contradicts the credit's other ids.
func (r *PersonRepository) matchBatchByID(ctx context.Context, b *personBatch, column string) error {
	wanted := map[string][]int{}
	for u, p := range b.people {
		if id := externalIDValue(p, column); id != "" && b.ids[u] == 0 {
			wanted[id] = append(wanted[id], u)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	rows, err := queryPersonIdentities(ctx, r.pool,
		fmt.Sprintf("SELECT %s FROM people WHERE %s = ANY($1::text[]) AND %s <> ''", personIdentityColumns, column, column),
		slices.Collect(maps.Keys(wanted)))
	if err != nil {
		return fmt.Errorf("batch lookup by %s: %w", column, err)
	}
	for id := range wanted {
		b.unheld[externalID{column, id}] = true
	}
	for _, row := range rows {
		delete(b.unheld, externalID{column, externalIDValue(row, column)})
		for _, u := range wanted[externalIDValue(row, column)] {
			if !ExternalIDsConflict(b.people[u], *b.candidate(row)) {
				b.resolve(u, row, b.people[u])
			}
		}
	}
	return nil
}

// dropContestedIDs forgets each free TMDB or IMDb id that credits of different
// people name. Nobody gets such an id, so no other credit may be matched on it.
// It runs once the stored holders of the named ids are known.
func (b *personBatch) dropContestedIDs() {
	type claimant struct {
		rowID  int64 // 0 for a credit that matched no stored person
		person models.Person
	}
	for _, column := range []string{tmdbIDColumn, imdbIDColumn} {
		held := map[string]bool{}
		for _, row := range b.stored {
			held[externalIDValue(row, column)] = true
		}
		claimants := map[string][]claimant{}
		contested := map[string]bool{}
		for u, p := range b.people {
			c := claimant{b.ids[u], p}
			if c.rowID != 0 {
				c.person = *b.known[c.rowID]
			}
			id := externalIDValue(p, column)
			if id == "" || held[id] || externalIDValue(c.person, column) != id {
				continue
			}
			if slices.ContainsFunc(claimants[id], func(other claimant) bool {
				return c.rowID != 0 && other.rowID != 0 && c.rowID != other.rowID ||
					ExternalIDsConflict(c.person, other.person)
			}) {
				contested[id] = true
			}
			claimants[id] = append(claimants[id], c)
		}
		if len(contested) == 0 {
			continue
		}
		forget := func(p *models.Person) {
			if contested[externalIDValue(*p, column)] {
				setExternalIDField(p, column, "")
			}
		}
		for u := range b.people {
			forget(&b.people[u])
		}
		for _, known := range b.known {
			forget(known)
		}
		for i := range b.fills {
			forget(&b.fills[i].incoming)
		}
	}
}

// matchBatchByName resolves the remaining credits onto the oldest namesake
// CanResolvePersonByName allows. It judges the namesakes as stored first, and
// only then with the ids this batch's credits add: such an id may turn out to
// be contested, and must not outrank one a namesake already holds.
func (r *PersonRepository) matchBatchByName(ctx context.Context, b *personBatch) error {
	wanted := map[string][]int{}
	for u, p := range b.people {
		if b.ids[u] == 0 && p.Name != "" {
			lower := strings.ToLower(p.Name)
			wanted[lower] = append(wanted[lower], u)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	rows, err := queryPersonIdentities(ctx, r.pool,
		"SELECT "+personIdentityColumns+" FROM people WHERE LOWER(name) = ANY($1::text[]) ORDER BY id",
		slices.Collect(maps.Keys(wanted)))
	if err != nil {
		return fmt.Errorf("batch lookup by name: %w", err)
	}
	for _, asStored := range []bool{true, false} {
		for _, row := range rows {
			for _, u := range wanted[strings.ToLower(row.Name)] {
				if b.ids[u] != 0 {
					continue
				}
				credit, known := b.people[u], *b.candidate(row)
				namesake := known
				if asStored {
					namesake = row
				}
				if CanResolvePersonByName(credit, namesake) && !ExternalIDsConflict(credit, known) {
					b.resolve(u, row, credit)
				}
			}
		}
		b.dropContestedIDs()
	}
	return nil
}

// matchFoldedIDs resolves the credits naming a TMDB or IMDb id that another
// credit of this batch is about to give a stored person, so they do not create
// a second one. It matches nothing on an id that two stored people would gain,
// or one stored person and a new credit that conflicts with them when the id's
// column starts. A claimant this step resolves can make a later one conflict;
// that order is not covered. A credit already resolved, by name included, stays
// where it is.
func (b *personBatch) matchFoldedIDs() {
	for _, column := range []string{tmdbIDColumn, imdbIDColumn} {
		gaining := map[string]int64{}
		for rowID, known := range b.known {
			id := externalIDValue(*known, column)
			if id == "" || externalIDValue(b.stored[rowID], column) != "" {
				continue
			}
			if _, ok := gaining[id]; ok {
				rowID = 0
			}
			gaining[id] = rowID
		}
		// A new credit that conflicts with the stored person, but names the
		// id, would gain it too.
		contested := map[string]bool{}
		for u, p := range b.people {
			id := externalIDValue(p, column)
			if rowID := gaining[id]; b.ids[u] == 0 && rowID != 0 && ExternalIDsConflict(p, *b.known[rowID]) {
				contested[id] = true
			}
		}
		for u, p := range b.people {
			id := externalIDValue(p, column)
			rowID, gained := gaining[id]
			switch {
			case !gained || b.ids[u] != 0:
			case rowID != 0 && ExternalIDsConflict(p, *b.known[rowID]):
				// It keeps the id, so dropClaimedExternalIDs takes it from both.
			case rowID == 0 || contested[id]:
				// Without the id, newPeople cannot fold this credit into a claimant.
				setExternalIDField(&b.people[u], column, "")
			default:
				b.resolve(u, b.stored[rowID], p)
			}
		}
	}
}

// newPeople splits the unresolved credits into the people to create: those a
// unique index guards, coalesced so one TMDB or IMDb id is inserted once, and
// the rest.
func (b *personBatch) newPeople() (identified, unindexed []*pendingPersonInsert, err error) {
	for u, p := range b.people {
		if b.ids[u] != 0 {
			continue
		}
		if p.TmdbID == "" && p.ImdbID == "" {
			unindexed = append(unindexed, &pendingPersonInsert{person: p, credits: []int{u}})
			continue
		}
		same := func(n *pendingPersonInsert) bool {
			return sharedNonEmptyID(p.TmdbID, n.person.TmdbID) ||
				sharedNonEmptyID(p.ImdbID, n.person.ImdbID) && !ExternalIDsConflict(p, n.person)
		}
		// An IMDb id that two TMDB people carry names neither of them.
		if i := slices.IndexFunc(identified, same); i >= 0 && !slices.ContainsFunc(identified[i+1:], same) {
			mergePersonFields(&identified[i].person, p)
			identified[i].credits = append(identified[i].credits, u)
			continue
		}
		n := &pendingPersonInsert{person: p, credits: []int{u}}
		if n.person.ID, err = nextPersonID(); err != nil {
			return nil, nil, err
		}
		identified = append(identified, n)
	}
	return identified, unindexed, nil
}

// moveUnindexed moves the pending people left with no TMDB or IMDb id, after
// contested ids were dropped, to those created under a name lock.
func moveUnindexed(identified, unindexed []*pendingPersonInsert) ([]*pendingPersonInsert, []*pendingPersonInsert) {
	stripped := func(n *pendingPersonInsert) bool { return n.person.TmdbID == "" && n.person.ImdbID == "" }
	for _, n := range identified {
		if stripped(n) {
			unindexed = append(unindexed, n)
		}
	}
	return slices.DeleteFunc(identified, stripped), unindexed
}

func nextPersonID() (int64, error) {
	idStr, err := idgen.NextID()
	if err != nil {
		return 0, fmt.Errorf("generate person id: %w", err)
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse generated id: %w", err)
	}
	return id, nil
}

// insertPeople inserts pending under their ids and returns the ids written. A
// row another writer's TMDB or IMDb id refuses is left out.
func insertPeople(ctx context.Context, q rowQuerier, pending []*pendingPersonInsert) (map[int64]bool, error) {
	n := len(pending)
	ids := make([]int64, n)
	names, sortNames, bios := make([]string, n), make([]string, n), make([]string, n)
	birthDates, deathDates := make([]*time.Time, n), make([]*time.Time, n)
	birthplaces, homepages := make([]string, n), make([]string, n)
	photoPaths, photoSourcePaths, photoThumbs := make([]string, n), make([]string, n), make([]string, n)
	tmdbIDs, imdbIDs, tvdbIDs, plexGUIDs := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, next := range pending {
		p := next.person
		ids[i], names[i], sortNames[i], bios[i] = p.ID, p.Name, p.SortName, p.Bio
		birthDates[i], deathDates[i] = p.BirthDate, p.DeathDate
		birthplaces[i], homepages[i] = p.Birthplace, p.Homepage
		photoPaths[i], photoSourcePaths[i], photoThumbs[i] = p.PhotoPath, p.PhotoSourcePath, p.PhotoThumbhash
		tmdbIDs[i], imdbIDs[i], tvdbIDs[i], plexGUIDs[i] = p.TmdbID, p.ImdbID, p.TvdbID, p.PlexGUID
	}

	rows, err := q.Query(ctx, `
		INSERT INTO people (id, name, sort_name, bio, birth_date, death_date, birthplace, homepage,
			photo_path, photo_source_path, photo_thumbhash, tmdb_id, imdb_id, tvdb_id, plex_guid)
		SELECT * FROM UNNEST(
			$1::bigint[], $2::text[], $3::text[], $4::text[], $5::date[], $6::date[],
			$7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::text[],
			$13::text[], $14::text[], $15::text[]
		)
		ON CONFLICT DO NOTHING
		RETURNING id`,
		ids, names, sortNames, bios, birthDates, deathDates,
		birthplaces, homepages, photoPaths, photoSourcePaths, photoThumbs, tmdbIDs, imdbIDs,
		tvdbIDs, plexGUIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("batch insert people: %w", err)
	}
	written, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("batch insert people: %w", err)
	}
	inserted := make(map[int64]bool, len(written))
	for _, id := range written {
		inserted[id] = true
	}
	return inserted, nil
}

// checkTakenIDs reports errPersonChanged when a fill lost an id to a person who
// did not hold it at the lookup. Credits may have joined the filled person on
// that id alone, so they have to be resolved again. An id already held at the
// lookup matched its holder there.
func (b *personBatch) checkTakenIDs() error {
	for _, f := range b.fills {
		if slices.ContainsFunc(f.taken, func(id externalID) bool { return b.unheld[id] }) {
			return errPersonChanged
		}
	}
	return nil
}

// insertIdentifiedPeople creates the people a unique index guards. Where
// another writer holds one of a person's ids, the id their credits shared may
// name someone else. It then reports errPersonChanged, or on the last attempt
// resolves each credit through FindOrCreate.
func (r *PersonRepository) insertIdentifiedPeople(ctx context.Context, b *personBatch, pending []*pendingPersonInsert, lastAttempt bool) error {
	if len(pending) == 0 {
		return nil
	}
	inserted, err := insertPeople(ctx, r.pool, pending)
	if err != nil {
		return err
	}
	if !lastAttempt && slices.ContainsFunc(pending, func(n *pendingPersonInsert) bool {
		return !inserted[n.person.ID] && len(n.credits) > 1
	}) {
		return errPersonChanged
	}
	for _, n := range pending {
		for _, u := range n.credits {
			if inserted[n.person.ID] {
				b.ids[u] = n.person.ID
				continue
			}
			credit := b.people[u]
			// An id dropped from the person is nobody's.
			if n.person.TmdbID == "" {
				credit.TmdbID = ""
			}
			if n.person.ImdbID == "" {
				credit.ImdbID = ""
			}
			if b.ids[u], err = r.FindOrCreate(ctx, credit); err != nil {
				return fmt.Errorf("batch insert people: %w", err)
			}
		}
	}
	return nil
}

// insertPeopleByName creates the people no unique index guards. It locks their
// names, in order so that two batches cannot deadlock, and looks again, so that
// concurrent writers of one name end on one row.
func (r *PersonRepository) insertPeopleByName(ctx context.Context, b *personBatch, pending []*pendingPersonInsert) error {
	if len(pending) == 0 {
		return nil
	}
	// Forget the rows read so far: another writer may have changed them, so
	// the matching and the fills from here on start from what the lock shows.
	b.stored, b.known = map[int64]models.Person{}, map[int64]*models.Person{}
	b.fills, b.fillAt = nil, map[int64]int{}
	if err := r.insertUnderNameLocks(ctx, b, pending); err != nil {
		return err
	}
	// Outside the locked transaction: a fill takes row locks.
	err := r.writePersonEnrichment(ctx, b.fills, nil, func() error {
		return r.execBatchPersonEnrichment(ctx, b.fills)
	})
	if err != nil {
		return fmt.Errorf("batch enrich people: %w", err)
	}
	return nil
}

func (r *PersonRepository) insertUnderNameLocks(ctx context.Context, b *personBatch, pending []*pendingPersonInsert) error {
	ctx, cancel := context.WithTimeout(ctx, batchPersonNameLockTimeout)
	defer cancel()
	// Each lookup must take a fresh snapshot after waiting for the name locks.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin person batch insert: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	candidates, err := lockPersonNames(ctx, tx, b, pending)
	if err != nil {
		return err
	}
	created, err := matchUnderNameLocks(b, pending, candidates)
	if err != nil {
		return err
	}
	if len(created) > 0 {
		inserted, err := insertPeople(ctx, tx, created)
		if err != nil {
			return err
		}
		// These rows carry no indexed id, so nothing may refuse one.
		if len(inserted) != len(created) {
			return fmt.Errorf("batch insert people: wrote %d of %d rows", len(inserted), len(created))
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit person batch insert: %w", err)
	}
	for _, n := range created {
		for _, u := range n.credits {
			b.ids[u] = n.person.ID
		}
	}
	return nil
}

// nameCandidate is a person a name-locked credit may resolve onto: a stored
// row, or one this batch is about to create.
type nameCandidate struct {
	person  *models.Person
	pending *pendingPersonInsert // nil for a stored row
}

// lockPersonNames locks every pending name and returns the stored people under
// them, by lowercased name.
func lockPersonNames(ctx context.Context, tx pgx.Tx, b *personBatch, pending []*pendingPersonInsert) (map[string][]nameCandidate, error) {
	names := map[string]string{} // lowercased name to a spelling of it
	for _, n := range pending {
		if n.person.Name != "" {
			names[strings.ToLower(n.person.Name)] = n.person.Name
		}
	}
	candidates := map[string][]nameCandidate{}
	if len(names) == 0 {
		return candidates, nil
	}
	keys := slices.Sorted(maps.Keys(names))
	locks := &pgx.Batch{}
	for _, key := range keys {
		locks.Queue(personNameLockSQL, names[key])
	}
	if err := tx.SendBatch(ctx, locks).Close(); err != nil {
		return nil, fmt.Errorf("lock person names: %w", err)
	}
	rows, err := queryPersonIdentities(ctx, tx,
		"SELECT "+personIdentityColumns+" FROM people WHERE LOWER(name) = ANY($1::text[]) ORDER BY id", keys)
	if err != nil {
		return nil, fmt.Errorf("batch lookup by name: %w", err)
	}
	for _, row := range rows {
		key := strings.ToLower(row.Name)
		candidates[key] = append(candidates[key], nameCandidate{person: b.candidate(row)})
	}
	return candidates, nil
}

// matchUnderNameLocks resolves each pending credit onto a stored or earlier
// pending namesake, and returns those that need a new row.
func matchUnderNameLocks(b *personBatch, pending []*pendingPersonInsert, candidates map[string][]nameCandidate) ([]*pendingPersonInsert, error) {
	var created []*pendingPersonInsert
	for _, n := range pending {
		key := strings.ToLower(n.person.Name)
		i := slices.IndexFunc(candidates[key], func(c nameCandidate) bool {
			return CanResolvePersonByName(n.person, *c.person)
		})
		if i < 0 {
			id, err := nextPersonID()
			if err != nil {
				return nil, err
			}
			n.person.ID = id
			created = append(created, n)
			candidates[key] = append(candidates[key], nameCandidate{person: &n.person, pending: n})
			continue
		}
		match := candidates[key][i]
		if match.pending != nil {
			mergePersonFields(match.person, n.person)
			match.pending.credits = append(match.pending.credits, n.credits...)
			continue
		}
		for _, u := range n.credits {
			b.resolve(u, *match.person, n.person)
		}
	}
	return created, nil
}

// results maps each input position to its person id.
func (b *personBatch) results(input []models.Person) []int64 {
	ids := make([]int64, len(input))
	for i, u := range b.index {
		if u < 0 {
			ids[i] = input[i].ID
		} else {
			ids[i] = b.ids[u]
		}
	}
	return ids
}
