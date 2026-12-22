package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/image/webp"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// UserSelection chooses one backup account: the target its preview showed
// (the local account id, or "new"), and the profiles to restore with the
// data types of each.
type UserSelection struct {
	Account  string             `json:"account"`
	Target   string             `json:"target"`
	Profiles []ProfileSelection `json:"profiles,omitempty"`
}

// ProfileSelection chooses one profile of a selected account.
type ProfileSelection struct {
	Profile   string   `json:"profile"`
	Target    string   `json:"target"`
	DataTypes []string `json:"data_types,omitempty"`
}

// ReportAccount is a restored account's outcome.
type ReportAccount struct {
	LocalID  int             `json:"local_id,omitempty"`
	Created  bool            `json:"created"`
	Profiles []ReportProfile `json:"profiles"`
	// Unmatched lists, by title, items the account's data names that this
	// server's catalog does not hold; their entries were left out.
	Unmatched []string `json:"unmatched,omitempty"`
	// Hidden lists, by title, items a profile's access here hides (its
	// libraries or maturity limits); their entries were left out.
	Hidden []string `json:"hidden,omitempty"`
}

// ReportProfile is one chosen profile's outcome.
type ReportProfile struct {
	ID      string       `json:"id"`
	Label   string       `json:"label"`
	LocalID string       `json:"local_id,omitempty"`
	Created bool         `json:"created"`
	Outcome string       `json:"outcome"`
	Reason  string       `json:"reason,omitempty"`
	Message string       `json:"message,omitempty"`
	Notes   []string     `json:"notes,omitempty"`
	Data    []ReportData `json:"data"`
}

// ReportData is what importing one data type did.
type ReportData struct {
	Type string `json:"type"`
	userdata.Result
}

// validateUserSelection checks a request's users before it is queued.
func validateUserSelection(users []UserSelection) error {
	seen := map[string]bool{}
	known := map[string]bool{}
	for _, id := range UserDataTypeIDs() {
		known[id] = true
	}
	validTarget := func(t string) bool { return t == TargetNew || (t != "" && len(t) <= 128) }
	for _, u := range users {
		if !validItemSegment(u.Account) || seen[u.Account] || !validTarget(u.Target) {
			return &SelectionError{Message: "users lists an invalid or repeated account, or one without a target"}
		}
		if u.Target != TargetNew {
			if n, err := strconv.Atoi(u.Target); err != nil || n <= 0 {
				return &SelectionError{Message: fmt.Sprintf("account %s names an invalid target %q", u.Account, u.Target)}
			}
		}
		seen[u.Account] = true
		profiles := map[string]bool{}
		for _, p := range u.Profiles {
			if !userdata.ValidContentID(p.Profile) || profiles[p.Profile] || !validTarget(p.Target) {
				return &SelectionError{Message: fmt.Sprintf("account %s lists an invalid or repeated profile", u.Account)}
			}
			profiles[p.Profile] = true
			types := map[string]bool{}
			for _, t := range p.DataTypes {
				if !known[t] || types[t] {
					return &SelectionError{Message: fmt.Sprintf("profile %s lists an unknown or repeated data type %q", p.Profile, t)}
				}
				types[t] = true
			}
		}
	}
	return nil
}

// lockPlanned takes the locks of what a plan compared with this server:
// the account here (pgstore.LockAccountForImport, as the import takes it),
// or the access group a new account joins (its row, for share). It reports
// whether it locked anything.
func lockPlanned(ctx context.Context, tx pgx.Tx, plan accountPlan) (bool, error) {
	switch {
	case plan.localID != 0:
		return true, pgstore.LockAccountForImport(ctx, tx, plan.localID)
	case plan.groupID != nil:
		_, err := tx.Exec(ctx, `SELECT 1 FROM access_groups WHERE id = $1 FOR SHARE`, *plan.groupID)
		return true, err
	}
	return false, nil
}

// applyAccount restores one selected account in the item's transaction. The
// account and its profiles are matched again here; a mapping that changed
// since the preview is left out. An account or profile found here is never
// changed (password, role, permissions, group, login and owner flags, PIN,
// and access stay); only missing profiles are added and chosen data merged.
func (a *applier) applyAccount(ctx context.Context, tx pgx.Tx, sel UserSelection) (applied, error) {
	// A restore is not an edit made on this server.
	ctx = profileedits.WithoutRecording(ctx)
	item := ReportItem{Kind: KindAccount, Label: sel.Account}
	ref, ok := a.rs.user(sel.Account)
	if !ok {
		return leftOut(item, ReasonNotInBackup, "The backup has no such account."), nil
	}
	doc, err := a.rs.loadUser(ref)
	if err != nil {
		return applied{}, err
	}
	planner := a.s.newUserPlanner(a.rs, tx, a.serverID, a.libraryMap())
	plan, err := planner.plan(ctx, doc)
	if err != nil {
		return applied{}, err
	}
	// What the plan compared is locked, and the plan made again under the
	// locks: the account here (its profiles and limits), or the access
	// group a new account joins, so an admin's change in between is seen.
	if locked, err := lockPlanned(ctx, tx, plan); err != nil {
		return applied{}, err
	} else if locked {
		originalID := plan.localID
		if plan, err = planner.plan(ctx, doc); err != nil {
			return applied{}, err
		}
		// A delete can win the account locks while this restore waits.
		// Report it as a deletion during restore even if replanning now
		// finds a different match or offers to create a new account.
		if originalID != 0 && plan.localID != originalID {
			if err := lockRestoreAccountRow(ctx, tx, originalID); err != nil {
				return applied{}, err
			}
		}
	}
	item.Label = plan.item.Label
	if !plan.item.Selectable {
		return leftOutFor(item, plan.item), nil
	}
	if !sameTarget(sel.Target, plan.target(), plan.item.Account.Match) {
		return leftOut(item, ReasonChanged, "The account this backup account maps to changed since the preview. Open the backup again."), nil
	}
	if message, err := missingPrimary(ctx, tx, doc, plan, sel); err != nil || message != "" {
		if err != nil {
			return applied{}, err
		}
		return leftOut(item, ReasonNeedsPrimary, message), nil
	}
	report := &ReportAccount{Profiles: []ReportProfile{}}
	item.Account = report
	if plan.localID == 0 {
		// A new account's id is this transaction's own; nothing else can
		// hold its locks before it commits.
		if plan.localID, err = a.createAccount(ctx, tx, doc, plan); err != nil {
			return applied{}, err
		}
		report.Created = true
		if doc.lockedCredentials > 0 {
			item.Notes = append(item.Notes, "A password or PIN in the backup used a format or cost this server does not accept; it was replaced, so set a new one.")
		}
	}
	// The account locks come first, before any profile is created or any
	// data row written (userdata.Preparer).
	if err := pgstore.LockAccountForImport(ctx, tx, plan.localID); err != nil {
		return applied{}, err
	}
	report.LocalID = plan.localID
	r := &accountRestore{a: a, tx: tx, doc: doc, plan: &plan, report: report, sameServer: planner.sameServer,
		profiles: map[string]string{}, changed: report.Created}
	if r.items, err = newItemResolver(ctx, tx, doc.Items, documentItems(doc)); err != nil {
		return applied{}, err
	}
	// Profiles of this account here, by source id: matched ones, and the
	// ones this restore creates, so shared collections reach them.
	for _, pp := range plan.profiles {
		if pp.localID != "" {
			r.profiles[pp.entry.ID] = pp.localID
		}
	}
	// The backup's primary profile first, so it takes the first free place
	// under the account's profile limit: an account without one here gets
	// it before any other (missingPrimary).
	profiles := slices.Clone(sel.Profiles)
	slices.SortStableFunc(profiles, func(a, b ProfileSelection) int {
		return boolRank(isPrimaryIn(doc, b.Profile)) - boolRank(isPrimaryIn(doc, a.Profile))
	})
	var chosen []chosenProfile
	for _, ps := range profiles {
		c, ok, err := r.choose(ctx, ps)
		if err != nil {
			return applied{}, err
		}
		if ok {
			chosen = append(chosen, c)
		}
	}
	if err := prepareImport(ctx, tx, r.preparedDocs(chosen)); err != nil {
		return applied{}, err
	}
	if err := r.importData(ctx, chosen); err != nil {
		return applied{}, err
	}
	report.Unmatched, report.Hidden = r.items.unmatchedTitles(), r.items.hiddenTitles()
	if len(report.Unmatched) > 0 {
		item.Notes = append(item.Notes, fmt.Sprintf("%d items are not in this server's catalog and were left out.", len(r.items.unmatched)))
	}
	return applied{item: accountOutcome(item, report, r.changed), after: r.afterCommit()}, nil
}

// isPrimaryIn reports whether the document's profile id is its primary.
func isPrimaryIn(doc *UserDocument, id string) bool {
	return slices.ContainsFunc(doc.Profiles, func(p ProfileEntry) bool { return p.ID == id && p.IsPrimary })
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// missingPrimary says why sel cannot restore the account, or "": an
// account with no primary profile here, a new one included, needs the
// backup's primary profile restored with any of its others, since only a
// primary profile manages a household (adds, edits, and removes its
// profiles) and a restore never makes another profile primary.
func missingPrimary(ctx context.Context, q queryer, doc *UserDocument, plan accountPlan, sel UserSelection) (string, error) {
	if len(sel.Profiles) == 0 {
		return "", nil
	}
	var primary *ProfileEntry
	for i := range doc.Profiles {
		if doc.Profiles[i].IsPrimary {
			primary = &doc.Profiles[i]
		}
	}
	if primary == nil || slices.ContainsFunc(sel.Profiles, func(p ProfileSelection) bool { return p.Profile == primary.ID }) {
		return "", nil
	}
	if plan.localID > 0 {
		var has bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_profiles WHERE user_id = $1 AND is_primary)`, plan.localID).Scan(&has); err != nil {
			return "", fmt.Errorf("checking the account's primary profile: %w", err)
		}
		if has {
			return "", nil
		}
	}
	return fmt.Sprintf("Restore its primary profile, %q, with it: the account has none here, and only a primary profile manages the household.", primary.Name), nil
}

// afterCommit is what follows the item's commit: the restored layouts are
// compared with the server's pages, and the server hears which items changed.
func (r *accountRestore) afterCommit() func(context.Context) {
	notify, pool, userID := r.itemsChanged(), r.a.s.opts.Pool, r.plan.localID
	return func(ctx context.Context) {
		compareRestoredLayouts(ctx, pool, userID)
		if notify != nil {
			notify(ctx)
		}
	}
}

// compareRestoredLayouts compares the overrides an import wrote without locks,
// from an older backup or a profile's own export, with the server's pages now,
// before an administrator edits them (sections.ClassifyAccountOverrides). After
// a failure the next start or the profile's next save compares them.
func compareRestoredLayouts(ctx context.Context, pool *pgxpool.Pool, userID int) {
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err == nil {
		err = sections.ClassifyAccountOverrides(ctx, sections.NewRepository(pool), store)
	}
	if err != nil {
		slog.WarnContext(ctx, "comparing restored section overrides failed", "component", "backup", "user_id", userID, "error", err)
	}
}

// itemsChanged tells the server, after the item commits, which items each
// profile's restored data names (RestoreTargets.ItemsChanged).
func (r *accountRestore) itemsChanged() func(context.Context) {
	notify := r.a.s.targets.ItemsChanged
	if notify == nil || len(r.resolved) == 0 {
		return nil
	}
	userID, resolved := r.plan.localID, r.resolved
	return func(context.Context) {
		for profileID, items := range resolved {
			notify(userID, profileID, items.Resolved())
		}
	}
}

// accountOutcome is restored when anything changed, else left out with the
// first left-out profile's reason, else unchanged.
func accountOutcome(item ReportItem, report *ReportAccount, changed bool) ReportItem {
	if changed {
		item.Outcome = OutcomeRestored
		if report.Created {
			item.Message = "Created the account."
		}
		return item
	}
	item.Outcome = OutcomeUnchanged
	for _, rp := range report.Profiles {
		if rp.Outcome == OutcomeLeftOut {
			item.Outcome, item.Reason, item.Message = OutcomeLeftOut, rp.Reason, rp.Message
			break
		}
	}
	return item
}

// documentItems lists the content ids every profile's data names.
func documentItems(doc *UserDocument) []string {
	var out []string
	for i := range doc.Profiles {
		p := &doc.Profiles[i]
		for _, t := range userDataTypes {
			if raw, ok := p.Data[t.ID()]; ok {
				// The reader validated every document.
				sum, _ := p.summary(t, raw)
				out = append(out, sum.Items...)
			}
		}
	}
	return out
}

// createAccount creates a new account with the backup's fields and records
// that this restore made it.
func (a *applier) createAccount(ctx context.Context, tx pgx.Tx, doc *UserDocument, plan accountPlan) (int, error) {
	user, err := auth.CreateRestoredAccountInTx(ctx, tx, restoredAccount(doc.Account, plan))
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO backup_restored_accounts (source_server_id, source_account_id, user_id) VALUES ($1, $2, $3)
		ON CONFLICT (source_server_id, source_account_id) DO UPDATE SET user_id = EXCLUDED.user_id, restored_at = now()`,
		a.rs.Index.ServerID, doc.Account.ID, user.ID); err != nil {
		return 0, fmt.Errorf("recording the restored account: %w", err)
	}
	return user.ID, nil
}

// accountRestore is one account's restore in progress.
type accountRestore struct {
	a          *applier
	tx         pgx.Tx
	doc        *UserDocument
	plan       *accountPlan
	report     *ReportAccount
	items      *itemResolver
	sameServer bool
	// profiles maps the account's source profile ids to profiles here.
	profiles map[string]string
	changed  bool
	// resolved records, by local profile id, the items each profile's
	// imported data names, for RestoreTargets.ItemsChanged after commit.
	resolved map[string]*userdata.RecordingItems
}

// chosenProfile is a profile whose data the restore merges.
type chosenProfile struct {
	plan *profilePlan
	sel  ProfileSelection
	// rep indexes report.Profiles.
	rep int
}

// choose revalidates one chosen profile, creating it when it is new, and
// adds it to the report. It returns false for a profile left out.
func (r *accountRestore) choose(ctx context.Context, ps ProfileSelection) (chosenProfile, bool, error) {
	rp := ReportProfile{ID: ps.Profile, Label: ps.Profile, Data: []ReportData{}}
	pp, err := r.resolveProfile(ctx, ps, &rp)
	if err != nil {
		return chosenProfile{}, false, err
	}
	c := chosenProfile{plan: pp, sel: ps, rep: len(r.report.Profiles)}
	r.report.Profiles = append(r.report.Profiles, rp)
	return c, pp != nil, nil
}

// resolveProfile finds the selected profile's plan here, or records in rp
// why it is left out and returns nil.
func (r *accountRestore) resolveProfile(ctx context.Context, ps ProfileSelection, rp *ReportProfile) (*profilePlan, error) {
	var pp *profilePlan
	for i := range r.plan.profiles {
		if r.plan.profiles[i].entry.ID == ps.Profile {
			pp = &r.plan.profiles[i]
		}
	}
	if pp == nil {
		rp.Outcome, rp.Reason, rp.Message = OutcomeLeftOut, ReasonNotInBackup, "The backup has no such profile."
		return nil, nil
	}
	rp.Label = pp.entry.Name
	switch {
	case !pp.preview.Selectable:
		rp.Outcome, rp.Reason, rp.Message = OutcomeLeftOut, pp.preview.Reason, pp.preview.Message
		return nil, nil
	case !sameTarget(ps.Target, pp.target(), pp.preview.Match):
		rp.Outcome, rp.Reason = OutcomeLeftOut, ReasonChanged
		rp.Message = "The profile this backup profile maps to changed since the preview. Open the backup again."
		return nil, nil
	}
	if pp.localID == "" {
		created, err := r.a.createProfile(ctx, r.tx, r.doc, *r.plan, pp, rp, !r.report.Created)
		if err != nil || !created {
			return nil, err
		}
		r.profiles[pp.entry.ID] = pp.localID
		r.changed = true
	}
	rp.LocalID = pp.localID
	return pp, nil
}

// visibleItems is the account's items as the profile here may see them:
// its libraries under the account's policy, and its maturity limits.
func (r *accountRestore) visibleItems(ctx context.Context, profileID string) (*filteredItems, error) {
	profile, err := pgstore.ProfileInTransaction(ctx, r.tx, r.plan.localID, profileID)
	if err != nil {
		return nil, err
	}
	if profile == nil {
		return nil, fmt.Errorf("profile %s is gone", profileID)
	}
	libraries, restricted := access.ProfileLibraries(r.plan.effective.LibraryIDs, profile)
	if !restricted {
		libraries = nil
	}
	return r.items.visibleTo(ctx, r.tx, contentFilter{libraries: libraries, limits: access.ProfileMaturity(profile, r.a.allowUnrated)})
}

// preparedDocs lists the documents the chosen profiles import, by type.
func (r *accountRestore) preparedDocs(chosen []chosenProfile) map[string][]userdata.Prepared {
	out := map[string][]userdata.Prepared{}
	for _, c := range chosen {
		for _, t := range userDataTypes {
			raw, ok := c.plan.entry.Data[t.ID()]
			if ok && slices.Contains(c.sel.DataTypes, t.ID()) {
				out[t.ID()] = append(out[t.ID()], userdata.Prepared{Owner: userdata.Owner{UserID: r.plan.localID, ProfileID: c.plan.localID}, Data: raw})
			}
		}
	}
	return out
}

// importData merges the chosen data types of the chosen profiles, one data
// type at a time across all of them, so the order profiles were chosen in
// changes nothing: every profile's collections exist before any profile's
// page layout or other data names one another profile shares.
func (r *accountRestore) importData(ctx context.Context, chosen []chosenProfile) error {
	targets := make([]userdata.Target, len(chosen))
	changed := make([]bool, len(chosen))
	for i, c := range chosen {
		target, err := r.importTarget(ctx, c)
		if err != nil {
			return err
		}
		targets[i], changed[i] = target, r.report.Profiles[c.rep].Created
	}
	for _, t := range userDataTypes {
		for i, c := range chosen {
			raw, ok := c.plan.entry.Data[t.ID()]
			if !ok || !slices.Contains(c.sel.DataTypes, t.ID()) {
				continue
			}
			res, err := t.Import(ctx, r.tx, targets[i], raw)
			if err != nil {
				return fmt.Errorf("profile %s %s: %w", c.plan.entry.Name, t.ID(), err)
			}
			rep := &r.report.Profiles[c.rep]
			rep.Data = append(rep.Data, ReportData{Type: t.ID(), Result: res})
			changed[i] = changed[i] || res.Changed()
		}
	}
	for i, c := range chosen {
		rep := &r.report.Profiles[c.rep]
		rep.Outcome = OutcomeUnchanged
		if changed[i] {
			rep.Outcome, r.changed = OutcomeRestored, true
		}
	}
	return nil
}

// importTarget is where one chosen profile's data is merged.
func (r *accountRestore) importTarget(ctx context.Context, c chosenProfile) (userdata.Target, error) {
	a := r.a
	items, err := r.visibleItems(ctx, c.plan.localID)
	if err != nil {
		return userdata.Target{}, err
	}
	recorded := &userdata.RecordingItems{Inner: items}
	if r.resolved == nil {
		r.resolved = map[string]*userdata.RecordingItems{}
	}
	r.resolved[c.plan.localID] = recorded
	target := userdata.Target{
		Owner:      userdata.Owner{UserID: r.plan.localID, ProfileID: c.plan.localID},
		SameServer: r.sameServer, Items: recorded, Now: a.s.opts.Now().UTC(),
		Library: mapIn(a.libraryMap()),
		Profile: func(id string) (string, bool) { local, ok := r.profiles[id]; return local, ok },
		WriteBlob: func(ctx context.Context, store, from, to string) error {
			return a.writeBlobFamily(ctx, blobStoreName(store), from, to)
		},
		HasBlob:            a.rs.HasBlob,
		PluginInstallation: a.pluginInstallation(ctx, r.tx),
		Unverified:         a.rs.unverified,
	}
	if a.adminCollections == nil {
		a.adminCollections = map[string]string{}
	}
	target.Collections = newCollectionMap(a.planner(r.tx), r.tx, a.libraryMap(), r.sameServer, a.adminCollections, r.doc).lookup(target)
	return target, nil
}

// sameTarget reports whether a selection's target is still the mapping: the
// same local id, or "new" for something an earlier run of this restore has
// since created (matched through the restore's own record).
func sameTarget(want, got, match string) bool {
	return want == got || (want == TargetNew && match == MatchRestored)
}

func blobStoreName(store string) string {
	if store == userdata.StoreOperational {
		return storeOperational
	}
	return storeAssets
}

// restoredAccount is the account a restore creates from a backup entry, with
// library ids mapped and the group the planner chose.
func restoredAccount(a AccountEntry, plan accountPlan) auth.RestoredAccount {
	p := a.Policy
	return auth.RestoredAccount{Email: a.Email, Username: a.Username, PasswordHash: a.PasswordHash, LocalPasswordLoginEnabled: a.LocalPasswordLoginEnabled,
		PasswordChangeRequired: a.PasswordChangeRequired, Enabled: a.Enabled, Role: a.Role, Permissions: a.Permissions, LibraryIDs: plan.libraries,
		MaxPlaybackQuality: p.MaxPlaybackQuality, MaxStreams: p.MaxStreams, MaxTranscodes: p.MaxTranscodes,
		MaxRemoteStreamBitrateKbps: p.MaxRemoteStreamBitrateKbps, MaxLocalStreamBitrateKbps: p.MaxLocalStreamBitrateKbps,
		TranscodeAllowed: p.TranscodeAllowed, AudioTranscodeAllowed: p.AudioTranscodeAllowed, MaxProfiles: p.MaxProfiles,
		DownloadAllowed: p.DownloadAllowed, DownloadTranscodeAllowed: p.DownloadTranscodeAllowed, RequestsAllowed: p.RequestsAllowed,
		AccessGroupID: plan.groupID}
}

func lockRestoreAccountRow(ctx context.Context, tx pgx.Tx, id int) error {
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, id).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("account %d was deleted during the restore: %w", id, err)
	} else if err != nil {
		return fmt.Errorf("locking account %d: %w", id, err)
	}
	return nil
}

// createProfile adds a missing profile with the backup's name, avatar, PIN
// hash, and access fields, its allowed libraries mapped (entries with no
// library here dropped, the restriction flag kept). It reports false when
// the account's profile limit here leaves no room. An account that existed
// before the restore (existing) is read FOR KEY SHARE first, before any avatar
// file is written: an account delete holds that row FOR UPDATE, so either the
// delete waits for this transaction's commit, or the account is gone and the
// restore writes nothing. A new account is this transaction's own.
func (a *applier) createProfile(ctx context.Context, tx pgx.Tx, doc *UserDocument, plan accountPlan, pp *profilePlan, rp *ReportProfile, existing bool) (bool, error) {
	count, err := pgstore.LockProfilesInTx(ctx, tx, plan.localID)
	if err != nil {
		return false, err
	}
	if existing {
		if err := lockRestoreAccountRow(ctx, tx, plan.localID); err != nil {
			return false, err
		}
	}
	if plan.profileLimit > 0 && count >= plan.profileLimit {
		rp.Outcome, rp.Reason = OutcomeLeftOut, ReasonProfileLimit
		rp.Message = fmt.Sprintf("The account already has %d profiles, its limit here.", count)
		return false, nil
	}
	e := pp.entry
	id := pgstore.NewProfileID()
	avatar, err := a.restoreAvatar(ctx, e.Avatar, plan.localID, id, rp)
	if err != nil {
		return false, err
	}
	primary, err := pgstore.CreateRestoredProfileInTx(ctx, tx, plan.localID, pgstore.RestoredProfile{
		ID: id, Name: e.Name, Avatar: avatar, IsPrimary: e.IsPrimary, PINHash: e.PINHash, IsChild: e.IsChild,
		MaxContentRating: e.MaxContentRating, MaxAdvisoryAge: e.MaxAdvisoryAge, RequireAdvisoryAge: e.RequireAdvisoryAge,
		RequestsBlocked: e.RequestsBlocked, ExcludedTags: access.NormalizeTags(e.ExcludedTags),
		LibraryRestrictionsEnabled: e.LibraryRestrictionsEnabled, AllowedLibraryIDs: pp.allowed, MaxPlaybackQuality: e.MaxPlaybackQuality,
	})
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO backup_restored_profiles (source_server_id, source_account_id, source_profile_id, user_id, profile_id) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (source_server_id, source_account_id, source_profile_id) DO UPDATE
			SET user_id = EXCLUDED.user_id, profile_id = EXCLUDED.profile_id, restored_at = now()`,
		a.rs.Index.ServerID, doc.Account.ID, e.ID, plan.localID, id); err != nil {
		return false, fmt.Errorf("recording the restored profile: %w", err)
	}
	pp.localID, rp.Created = id, true
	// A profile that became the primary has its account's libraries instead
	// of its allowed ones.
	if pp.preview.LibrariesLeftOut > 0 && !primary {
		rp.Notes = append(rp.Notes, fmt.Sprintf("%d of its allowed libraries are not on this server and were left out.", pp.preview.LibrariesLeftOut))
	}
	if pp.preview.NoLibraryAccess && !primary {
		rp.Notes = append(rp.Notes, "None of its allowed libraries are on this server, so it has no library access.")
	}
	return true, nil
}

// avatarMissingNote is the note on a profile whose uploaded avatar the backup
// lacks or carries damaged.
const avatarMissingNote = "Its avatar was missing from the backup."

// avatarDisplayVariant is the variant name of a versioned avatar's display
// file, w256.webp; the original is artworkkey.OriginalVariant.
const avatarDisplayVariant = "w256"

// maxAvatarDisplayBytes is the most a display file may be: the bound the
// Jellyfin route reads (jellycompat maxUserAvatarBytes).
const maxAvatarDisplayBytes = 2 << 20

// restoreAvatar copies an uploaded avatar under the new profile's key
// before the row that references it, and returns the avatar to store. An
// uploaded avatar the backup lacks is dropped; a preset or https avatar is
// kept as it is. A version folder keeps its name and both its files, after
// every check an upload's output meets (restoreVersionedAvatar); any other
// uploaded avatar is copied flat.
func (a *applier) restoreAvatar(ctx context.Context, avatar string, userID int, profileID string, rp *ReportProfile) (string, error) {
	key := avatarBlob(avatar)
	switch {
	case key == "" && strings.Contains(avatar, "://") && !strings.HasPrefix(avatar, "https://"):
		return "", nil
	case key == "":
		return avatar, nil
	case !a.rs.HasBlob(key):
		rp.Notes = append(rp.Notes, avatarMissingNote)
		return "", nil
	}
	if parts, ok := artworkkey.ParseAvatarKey(key); ok && parts.Revision != "" {
		return a.restoreVersionedAvatar(ctx, key, parts, userID, profileID, rp)
	}
	to := fmt.Sprintf("profile-avatars/%d/%s/%s", userID, profileID, path.Base(key))
	if err := a.writeBlobFamily(ctx, storeOperational, key, to); err != nil {
		return "", err
	}
	return uploadedAvatarPrefix + to, nil
}

// restoreVersionedAvatar restores an avatar the backup names by a version
// folder (key, parsed as parts): both files, under the same folder name in the
// new profile's prefix. Nothing is written until every check has passed. A
// file the upload path would refuse fails the item (checkRestoredBlob, as a
// legacy avatar's does); a pair that is not what an upload produces, or whose
// folder is not its hash, drops the avatar with the usual note, so a
// tampered file never takes a week-long cache entry under a hash name.
func (a *applier) restoreVersionedAvatar(ctx context.Context, key string, parts artworkkey.AvatarKeyParts, userID int, profileID string, rp *ReportProfile) (string, error) {
	store, err := a.blobStore(storeOperational)
	if err != nil {
		return "", err
	}
	// The original first, as an upload writes them.
	variants := [2]string{artworkkey.OriginalVariant, avatarDisplayVariant}
	var from, to [2]string
	for i, variant := range variants {
		from[i] = path.Dir(key) + "/" + variant + ".webp"
		to[i] = artworkkey.AvatarKey(userID, profileID, parts.Revision, variant)
		if !a.rs.HasBlob(from[i]) {
			rp.Notes = append(rp.Notes, avatarMissingNote)
			return "", nil
		}
	}
	var data [2][]byte
	for i := range variants {
		if data[i], err = a.readBlob(from[i], to[i]); err != nil {
			return "", err
		}
		if err := checkRestoredBlob(to[i], data[i]); err != nil {
			return "", err
		}
	}
	if parts.Variant != artworkkey.OriginalVariant || !isUploadedAvatarPair(parts.Revision, data[0], data[1]) {
		rp.Notes = append(rp.Notes, avatarMissingNote)
		return "", nil
	}
	for i := range variants {
		if err := createBlob(ctx, store, to[i], data[i]); err != nil {
			return "", err
		}
	}
	return uploadedAvatarPrefix + to[0], nil
}

// isUploadedAvatarPair reports whether original and display are what an
// avatar upload makes, and revision is their hash: both WebP, the display
// file 256 px square and within maxAvatarDisplayBytes, and
// imageutil.VariantResult.Revision of the two equal to the folder name.
func isUploadedAvatarPair(revision string, original, display []byte) bool {
	if len(display) > maxAvatarDisplayBytes {
		return false
	}
	if config, err := webp.DecodeConfig(bytes.NewReader(display)); err != nil || config.Width != 256 || config.Height != 256 {
		return false
	}
	if _, err := webp.DecodeConfig(bytes.NewReader(original)); err != nil {
		return false
	}
	pair := &imageutil.VariantResult{Ext: ".webp", Variants: []imageutil.Variant{
		{Key: artworkkey.OriginalVariant, Data: original},
		{Key: avatarDisplayVariant, Data: display},
	}}
	return pair.Revision() == revision
}

// writeBlobFamily writes a carried original and the variants the archive
// carries beside it into the directory of to.
func (a *applier) writeBlobFamily(ctx context.Context, store, from, to string) error {
	family := a.rs.blobFamily(from)
	if len(family) == 0 {
		return fmt.Errorf("%s: %w", from, ErrNotFound)
	}
	dir := path.Dir(to)
	for _, key := range family {
		dest := to
		if key != from {
			dest = dir + "/" + path.Base(key)
		}
		if err := a.writeBlobTo(ctx, store, key, dest); err != nil {
			return err
		}
	}
	return nil
}

// pluginInstallation maps a source plugin installation to the one here: the
// restore set's plugins section names its plugin, and the one installation
// here of that plugin with the capability is the same one, whether this
// restore installed it or it was here already. None, or more than one, maps
// nothing.
func (a *applier) pluginInstallation(ctx context.Context, q queryer) func(int, string) (int, bool) {
	type key struct {
		id         int
		capability string
	}
	known := map[key]int{}
	return func(installationID int, capabilityID string) (int, bool) {
		k := key{installationID, capabilityID}
		if local, seen := known[k]; seen {
			return local, local > 0
		}
		local, ok := a.lookUpPluginInstallation(ctx, q, installationID, capabilityID)
		known[k] = local
		return local, ok
	}
}

func (a *applier) lookUpPluginInstallation(ctx context.Context, q queryer, installationID int, capabilityID string) (int, bool) {
	pluginID := ""
	for _, d := range a.rs.Plugins {
		if d.InstallationID == installationID {
			pluginID = d.PluginID
		}
	}
	if pluginID == "" {
		return 0, false
	}
	ids, err := collectStringsArgs(ctx, q, `
		SELECT DISTINCT i.id::text FROM plugin_installations i
		JOIN plugin_capabilities c ON c.plugin_installation_id = i.id
		WHERE i.plugin_id = $1 AND c.capability_id = $2`, pluginID, capabilityID)
	if err != nil || len(ids) != 1 {
		return 0, false
	}
	local, err := strconv.Atoi(ids[0])
	return local, err == nil
}
