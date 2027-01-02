package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// Selective restore reads a backup's restore set, previews it against this
// server, and applies the chosen items as a backup_restore admin job.
// docs/architecture/backups.md describes the rules; this file holds the
// shared types.

// Item statuses a preview reports against this server.
const (
	ItemOnThisServer    = "on_this_server"
	ItemNotOnThisServer = "not_on_this_server"
	ItemDiffers         = "differs"
	ItemFolderMissing   = "folder_missing"
	ItemAmbiguous       = "ambiguous"
	ItemNeedsAnotherKey = "needs_another_key"
	// SettingKeptStricter is a setting whose backup value would widen
	// access (AccessSettingWider): a restore keeps the live value.
	SettingKeptStricter = "kept_stricter"
	// SettingCleared is a service secret a restore clears, or the service's
	// switch it turns off: the restore changes where the service connects,
	// and the backup has no secret this server can read for it.
	SettingCleared = "cleared"
	// SettingUnverifiedBackup is a setting that connects to an outside
	// service, which a backup this server cannot verify never restores.
	SettingUnverifiedBackup = "unverified_backup"
	// SettingManagedByEnvironment is a setting a restore keeps as it is
	// here: this server's environment sets it, or sets another setting of
	// the outside-service connection it belongs to (outboundBundles).
	SettingManagedByEnvironment = "managed_by_environment"
	// SettingRestored is a setting a restore wrote, in its report.
	SettingRestored = "restored"
)

// Reasons an item cannot be chosen, is restored only in part, or was left
// out. Clients switch on these; messages are for display.
const (
	ReasonSame                 = "same"
	ReasonPathInUse            = "path_in_use"
	ReasonFolderMissing        = "folder_missing"
	ReasonLibraryNotRestorable = "library_not_restorable"
	ReasonLibraryNotMapped     = "library_not_mapped"
	ReasonAmbiguousName        = "ambiguous_name"
	ReasonNeedsAnotherKey      = "needs_another_key"
	ReasonConfigNeedsKey       = "config_needs_another_key"
	ReasonOtherVersion         = "other_version"
	ReasonItemNotOnThisServer  = "item_not_on_this_server"
	ReasonFileMissing          = "file_missing"
	ReasonNotInBackup          = "not_in_backup"
	ReasonChanged              = "changed_since_preview"
	// ReasonTemplateNotAvailable: a template collection whose template this
	// server's catalog does not have, or one that does not suit the library.
	ReasonTemplateNotAvailable = "template_not_available"
	// ReasonCollectionNotMapped: a page section naming a collection that is
	// neither here nor restorable.
	ReasonCollectionNotMapped = "collection_not_mapped"
	// ReasonUnreadable marks an entry the restore-set reader left out
	// (RestoreSet.Unusable).
	ReasonUnreadable = "unreadable"
	// ReasonFilesMissingHere: an image this server already shows, whose
	// files are missing from its storage; restoring writes them back and
	// changes nothing else.
	ReasonFilesMissingHere = "files_missing_here"
	// ReasonNeedsInstall: a plugin this server does not have. A restore
	// never installs one from a backup; an admin installs it from a plugin
	// catalog and restores it again for its settings.
	ReasonNeedsInstall = "needs_install"
	// ReasonKeptStricter: every setting of the page that differs would
	// widen access, so the live values stay. A page kept back for several
	// reasons carries the first (settingCounts.keptBack).
	ReasonKeptStricter = "kept_stricter"
	// ReasonUnverifiedBackup: what the item would restore connects to
	// outside services, which a backup this server cannot verify never
	// restores.
	ReasonUnverifiedBackup = "unverified_backup"
	// ReasonOverRestoreBudget: the item's collection metadata would take
	// one restore, or one library, past what a restore writes.
	ReasonOverRestoreBudget = "over_restore_budget"
	// ReasonManagedByEnvironment: this server's environment sets every
	// setting of the page that differs, or the connection it belongs to, so
	// the live values stay.
	ReasonManagedByEnvironment = "managed_by_environment"
)

// Report outcomes.
const (
	OutcomeRestored  = "restored"
	OutcomeUnchanged = "unchanged"
	OutcomeLeftOut   = "left_out"
	OutcomeFailed    = "failed"
)

// Item kinds.
const (
	KindSettingsPage = "settings_page"
	KindPlugin       = "plugin"
	KindLibrary      = "library"
	KindCollection   = "collection"
	KindItemArtwork  = "item_artwork"
	KindBranding     = "branding"
	// KindTemplateCollection is a collection a template bundle created.
	KindTemplateCollection = "template_collection"
	// KindHomeSection is an admin home or library page section.
	KindHomeSection = "home_section"
)

// OperationRestore is the status row's operation while a restore holds the
// lock.
const OperationRestore = "restore"

// ErrDigestMismatch refuses a restore whose source changed since its
// preview.
var ErrDigestMismatch = errors.New("the backup changed since it was previewed; open it again")

// RestoreTargets are the write paths a restore applies through. Each takes
// the caller's transaction, so an item's writes commit with its fenced
// outcome, and returns work to run after that commit (events, restart flags,
// follow-up scans). They are built with the API handlers, after the service.
type RestoreTargets struct {
	// ApplySettings writes values through the admin settings write path in
	// tx and reports the keys that apply after a restart. A non-nil check
	// runs under the settings lock with the stored values, before anything
	// is written; its error refuses the write.
	ApplySettings func(ctx context.Context, tx pgx.Tx, values map[string]string, check func(stored map[string]string) error) (restartKeys []string, after func(context.Context), err error)
	// EnvironmentValue reports whether this server's environment sets key,
	// which ApplySettings then refuses to change (managed_by_environment),
	// and the value it overrides the stored one with (empty: the stored value
	// is in effect). A restore compares the backup with the value in effect
	// and never writes the key. Nil: the environment sets no setting.
	EnvironmentValue func(key string) (value string, ok bool)
	Plugins          PluginRestorer
	// LibraryCreated runs the library editor's follow-ups for a committed
	// new library: sections, provider chain, monitoring, and the first scan.
	// It may run again after a crash, so each step must be idempotent and
	// must not overwrite setup an admin made since.
	LibraryCreated func(ctx context.Context, id int) error
	// LibrarySectionsCreated seeds a restored library's default and home
	// sections where none exist, once the restore wrote any it carries.
	LibrarySectionsCreated func(ctx context.Context, id int) error
	// PluginInstalled runs a restored installation's follow-ups: the
	// lifecycle change (EventPluginsChanged) and the provider-chain sync an
	// upload performs. Like LibraryCreated it may run again.
	PluginInstalled func(ctx context.Context, installationID int) error
	// ArtworkChanged announces artwork published for an item.
	ArtworkChanged func(ctx context.Context, contentID, parentContentID string)
	// TrackArtwork registers an artwork revision's objects with the
	// revision collector (catalog.ArtworkRevisionTracker), as the image
	// cache does around its uploads. Nil tracks nothing.
	TrackArtwork func(ctx context.Context, originalPath, imageType string, objectKeys []string) error
	// ReserveArtwork reserves the exact keys of an admin collection image with
	// the revision collector inside the item's transaction, as an upload
	// reserves its keys before writing them (catalog.ReserveArtworkInTx). It
	// reports held while a collector worker processes the path; the restore
	// of that collection's art then fails and can be run again. It runs in the
	// item's own transaction because the item holds a pool connection and a
	// pool of one has no second one. Nil reserves nothing.
	ReserveArtwork func(ctx context.Context, tx pgx.Tx, originalPath, imageType string, objectKeys []string) (held bool, err error)
	// CheckFolder validates a library folder as the library editor does.
	CheckFolder func(ctx context.Context, path string) error
	// CreateJob queues the backup_restore admin job.
	CreateJob func(ctx context.Context, userID int, req RestoreRequest) (*models.AdminJob, error)
	// CancelJob cancels a restore job StartRestore queued but could not
	// keep (it lost the lock meanwhile).
	CancelJob func(ctx context.Context, id string) error
	// TemplateCollection returns the collection a bundle apply creates from
	// a template for a library of libraryType, with every default, and the
	// template's title; ErrTemplateNotAvailable when this server's catalog
	// has no such template or it does not suit the library.
	TemplateCollection func(bundleID, templateID string, libraryID int, libraryType string) (TemplateDefaults, error)
	// TemplateTitle names a template in this server's catalog.
	TemplateTitle func(templateID string) (string, bool)
	// TemplateCollectionCreated finishes a restored template collection
	// after its commit: its template poster, its first sync, and its next
	// scheduled sync. It may run again, and a failure is retried.
	TemplateCollectionCreated func(ctx context.Context, collectionID string) error
	// CheckSection validates a page section as the admin section editor
	// does; create marks a new row.
	CheckSection func(sectionType, scope string, libraryID *int, config json.RawMessage, create bool) error
	// CheckLibrary and CheckCollection validate a library or an admin
	// collection as the editor's create command does. A restore offers no
	// entry they refuse.
	CheckLibrary    func(catalog.CreateFolderInput) error
	CheckCollection func(catalog.CreateLibraryCollectionInput) error
	// ItemsChanged hears, after an account's item commits, which items each
	// restored profile's data names (ProfileTransfer.SetItemsChanged).
	ItemsChanged ItemsChanged
	// SmartCollectionCreated refreshes a committed smart collection's item
	// count, as the editor does after creating one.
	SmartCollectionCreated func(ctx context.Context, collectionID string) error
}

// TemplateDefaults is a template collection as a bundle apply creates it.
type TemplateDefaults struct {
	Title      string
	Input      catalog.CreateLibraryCollectionInput
	NeedsSetup bool
}

// ErrTemplateNotAvailable reports a template this server's catalog does not
// have, or one that does not suit the library.
var ErrTemplateNotAvailable = errors.New("this server's collection templates do not include this template")

// PluginRestorer is the plugin write path a restore uses.
type PluginRestorer interface {
	// PrepareRestorePlugin reads what RestorePlugin needs from outside the
	// database (the installed manifest, through the plugin archive cache)
	// before the restore's transaction opens: that cache's lock is held by
	// readers that wait on the pool.
	PrepareRestorePlugin(ctx context.Context, pluginID string) error
	RestorePlugin(ctx context.Context, tx pgx.Tx, in plugins.RestoreInstallationInput) (plugins.RestoreInstallationResult, func(context.Context), error)
	DecodeStoredConfig(installationID int, key string, stored []byte) (map[string]any, error)
}

// SetRestoreTargets wires selective restore.
func (s *Service) SetRestoreTargets(t RestoreTargets) { s.targets = t }

// RestoreRequest is a restore job's payload: the source (a backup of this
// server, or an uploaded restore set), the digest its preview returned, and
// the chosen item ids by section.
type RestoreRequest struct {
	BackupID string `json:"backup_id"`
	// UploadID names an uploaded restore set instead of a backup.
	UploadID  string              `json:"upload_id,omitempty"`
	Digest    string              `json:"digest"`
	Selection map[string][]string `json:"selection"`
	// Users are the chosen accounts of the users section, with their
	// targets, profiles, and data types.
	Users []UserSelection `json:"users,omitempty"`
	// AcceptUnauthenticated is the admin's confirmation to restore from a
	// backup whose manifest this server cannot authenticate
	// (RestorePreview.Authenticated false).
	AcceptUnauthenticated bool `json:"accept_unauthenticated,omitempty"`
}

// maxSelectedItems bounds one restore request.
const maxSelectedItems = 100_000

// FencedUpdate is the job row update a fenced transaction records.
type FencedUpdate struct {
	Result  any
	Current int
	Total   int
	Message string
}

// RestoreRun is one claimed restore job, as the admin job runner hands it
// over.
type RestoreRun struct {
	// JobID names the run's item outcome rows (backup_restore_items); a
	// run without one gets an id of its own.
	JobID   string
	Payload []byte
	// Fenced runs fn in a transaction that locks the job row first,
	// requiring it running under this worker's claim, and records fn's update
	// in the same transaction.
	Fenced    func(ctx context.Context, fn func(pgx.Tx) (FencedUpdate, error)) error
	Published func(ctx context.Context)
}

// restoreSource names a restore set: a backup of this server, or an
// uploaded restore set.
type restoreSource struct{ backupID, uploadID string }

func (r RestoreRequest) source() restoreSource {
	return restoreSource{backupID: r.BackupID, uploadID: r.UploadID}
}

// locatedSource is a restore set as its manifest records it.
type locatedSource struct {
	// digest is of the stored bytes, encrypted or not, frozen in the
	// manifest or at upload completion; the opened reader hashes them as
	// it reads.
	digest string
	// indexSHA256 is the index's digest the manifest records.
	indexSHA256 string
	// authenticated is set when the manifest verified under this server's
	// SECRET_KEY (Manifest.checkMAC) and records the index's digest: a read
	// then checks every byte against it before decoding any. A manifest of
	// another key cannot verify.
	authenticated bool
	// uploaded marks an uploaded restore set, whose digest was taken when
	// the upload completed.
	uploaded bool
	// open opens the set's plaintext, decrypting an encrypted one.
	open func(context.Context) (*storedReader, error)
}

// locate reads a source's manifest, which completeBackup refuses when it
// was changed after the backup wrote it, and returns its restore set. An
// encrypted backup this server's key cannot open is refused here, before
// anything is read.
func (s *Service) locate(ctx context.Context, src restoreSource) (locatedSource, error) {
	if src.uploadID != "" {
		digest, keys, err := s.completedUpload(ctx, src.uploadID)
		if err != nil {
			return locatedSource{}, err
		}
		// An upload has no manifest this server wrote: nothing in it can be
		// authenticated, so it reads only with the admin's confirmation.
		return locatedSource{digest: digest, uploaded: true, open: func(ctx context.Context) (*storedReader, error) {
			return s.openUploaded(s.openParts(ctx, keys))
		}}, nil
	}
	b, err := s.completeBackup(ctx, src.backupID)
	if err != nil {
		return locatedSource{}, err
	}
	entry, ok := b.manifest.object(RestoreSetName)
	if b.manifest.RestoreSet == nil || !ok {
		return locatedSource{}, ErrNoRestoreSet
	}
	if err := s.readable(b.manifest); err != nil {
		return locatedSource{}, err
	}
	index := b.manifest.RestoreSet.IndexSHA256
	return locatedSource{digest: entry.SHA256, indexSHA256: index, authenticated: b.manifest.authenticated && index != "", open: func(ctx context.Context) (*storedReader, error) {
		return s.openPlain(ctx, b, RestoreSetName)
	}}, nil
}

// ErrUnauthenticated refuses restoring from a backup this server cannot
// authenticate (written under another SECRET_KEY) without the admin's
// confirmation: anyone who can write its destination could have changed it.
var ErrUnauthenticated = &SelectionError{Message: "this server cannot authenticate this backup (it was written under another SECRET_KEY, or by a build that did not record what checking it needs), so it cannot tell whether the backup was changed since; confirm to open and restore from it anyway"}

// readStoredRestoreSet reads a restore set from body and records the digest
// of the stored bytes it read, which is what manifests and uploads freeze.
// A non-empty digest is the one the stored bytes must have: the read checks
// it once the whole archive is read and before it decodes any document.
func readStoredRestoreSet(ctx context.Context, body *storedReader, opts ReadOptions, digest, mismatch string) (*RestoreSet, error) {
	if digest != "" {
		opts.Verify = func() error {
			stored, err := body.storedEntry(RestoreSetName)
			if err != nil {
				return err
			}
			if stored.SHA256 != digest {
				return errors.New(mismatch)
			}
			return nil
		}
	}
	rs, err := ReadRestoreSet(ctx, body, opts)
	if err != nil {
		return nil, err
	}
	stored, err := body.storedEntry(RestoreSetName)
	if err != nil {
		rs.Cleanup()
		return nil, fmt.Errorf("restore set: %w", err)
	}
	rs.Digest = stored.SHA256
	return rs, nil
}

// openRestoreSet reads a source's restore set, checking it against the
// digests its manifest records before decoding what it holds: the index
// before it is decoded when the manifest is authenticated, and the whole
// archive before any document. A non-nil extract writes the blobs it picks
// to a temporary directory the caller removes with Cleanup.
func (s *Service) openRestoreSet(ctx context.Context, located locatedSource, extract func(key string) bool) (*RestoreSet, error) {
	body, err := located.open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	opts := ReadOptions{Extract: extract}
	if extract != nil {
		opts.ExtractDir = os.TempDir()
	}
	if located.authenticated {
		opts.IndexSHA256 = located.indexSHA256
	}
	mismatch := RestoreSetName + " does not match the checksum in its manifest"
	if located.uploaded {
		mismatch = "the uploaded restore set no longer matches the checksum taken when it was uploaded"
	}
	rs, err := readStoredRestoreSet(ctx, body, opts, located.digest, mismatch)
	if err != nil {
		if errors.Is(err, ErrRestoreSetTooNew) || errors.Is(err, ErrNotEnoughTempSpace) || errors.As(err, new(*tempStorageError)) || ctx.Err() != nil {
			return nil, err
		}
		return nil, &InvalidRestoreSetError{Err: err}
	}
	return rs, nil
}

// previewSet returns a source's validated restore set for a preview,
// sharing one read among previews of the same archive (restoreSetCache),
// and the release the caller runs once done with it. A source this server
// cannot authenticate is read only with the admin's confirmation (accept);
// without it nothing inside the archive is parsed (ErrUnauthenticated).
func (s *Service) previewSet(ctx context.Context, src restoreSource, accept bool) (*RestoreSet, func(), bool, error) {
	located, err := s.locateConfirmed(ctx, src, accept)
	if err != nil {
		return nil, nil, false, err
	}
	rs, release, err := s.cachedSet(ctx, located)
	return rs, release, located.authenticated, err
}

// locateConfirmed is locate, refusing a source this server cannot
// authenticate unless accept confirms it.
func (s *Service) locateConfirmed(ctx context.Context, src restoreSource, accept bool) (locatedSource, error) {
	located, err := s.locate(ctx, src)
	if err != nil {
		return locatedSource{}, err
	}
	if !located.authenticated && !accept {
		return locatedSource{}, ErrUnauthenticated
	}
	return located, nil
}

// cachedSet is the located restore set as previews share it, with the
// release of the caller's reference (restoreSetCache.get).
func (s *Service) cachedSet(ctx context.Context, located locatedSource) (*RestoreSet, func(), error) {
	return s.restoreSets.get(ctx, located.digest, func(ctx context.Context) (*RestoreSet, error) {
		rs, err := s.openRestoreSet(ctx, located, nil)
		if errors.Is(err, ErrNotEnoughTempSpace) && s.restoreSets.evictIdle() {
			// Sets no preview holds were taking the room.
			rs, err = s.openRestoreSet(ctx, located, nil)
		}
		if rs != nil {
			rs.fromUnverified = !located.authenticated
		}
		return rs, err
	})
}

// StartRestore checks a request and queues the restore job. Nothing is read
// beyond the manifest: the job reads the restore set, under the lock.
//
// The source is checked again and the job created under the subsystem lock,
// which backup deletion, rotation, and upload deletion and expiry hold
// while they check the queued restore's source: either they see the job, or
// the job's check sees the source gone. The lock is released once the job
// is queued; its worker takes it again.
func (s *Service) StartRestore(ctx context.Context, userID int, req RestoreRequest) (*models.AdminJob, error) {
	if s.targets.CreateJob == nil || s.opts.Locker == nil {
		return nil, errors.New("selective restore is not available on this server")
	}
	if (req.BackupID == "") == (req.UploadID == "") {
		return nil, &SelectionError{Message: "a restore names one backup or one upload"}
	}
	total := len(req.Users)
	if err := validateUserSelection(req.Users); err != nil {
		return nil, err
	}
	for section, ids := range req.Selection {
		if _, known := sectionByID(section); !known || section == SectionUsers {
			return nil, &SelectionError{Message: fmt.Sprintf("section %q is not one a restore applies", section)}
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || len(id) > 512 || seen[id] {
				return nil, &SelectionError{Message: fmt.Sprintf("section %q lists an empty, overlong, or repeated item", section)}
			}
			seen[id] = true
		}
		total += len(ids)
	}
	if total == 0 {
		return nil, &SelectionError{Message: "choose at least one item to restore"}
	}
	if total > maxSelectedItems {
		return nil, &SelectionError{Message: fmt.Sprintf("a restore can apply at most %d items", maxSelectedItems)}
	}
	held, err := s.opts.Locker.TryLock(ctx)
	if err != nil {
		return nil, err
	}
	defer held.Release(context.WithoutCancel(ctx))
	ctx, cancel := withLost(ctx, held)
	defer cancel()
	located, err := s.locate(ctx, req.source())
	if err != nil {
		return nil, err
	}
	if req.Digest != located.digest {
		return nil, ErrDigestMismatch
	}
	if !located.authenticated && !req.AcceptUnauthenticated {
		return nil, ErrUnauthenticated
	}
	job, err := s.targets.CreateJob(ctx, userID, req)
	if err != nil {
		return nil, err
	}
	// The job row is written on the pool. A delete of this source checks for
	// a queued restore under the lock, so the job must have committed while
	// this request still held it: a statement on the lock's own session
	// fails once the lock is gone, and the job is then canceled.
	if _, err := held.Exec(ctx, `SELECT 1`); err != nil {
		if s.targets.CancelJob != nil {
			if cancelErr := s.targets.CancelJob(context.WithoutCancel(ctx), job.ID); cancelErr != nil {
				slog.WarnContext(ctx, "canceling a restore queued without the lock failed", "component", "backup", "job_id", job.ID, "error", cancelErr)
			}
		}
		return nil, fmt.Errorf("the backup lock was lost while the restore was queued; start it again: %w", err)
	}
	return job, nil
}

// ErrBackupInUse refuses deleting a backup a queued or running restore
// reads.
var ErrBackupInUse = errors.New("a restore from this backup is queued or running")

// activeRestoreSource returns the source of the restore queued or running
// now; zero when there is none. The caller holds the subsystem lock, under
// which restores are queued (StartRestore), so no restore is queued between
// this read and what the caller then deletes. It fails closed: a server
// that cannot read its restore jobs deletes nothing a restore might read.
func (s *Service) activeRestoreSource(ctx context.Context) (restoreSource, error) {
	if s.opts.ActiveRestore == nil {
		return restoreSource{}, errors.New("this server cannot read its queued restores")
	}
	active, err := s.opts.ActiveRestore(ctx)
	if err != nil {
		return restoreSource{}, fmt.Errorf("reading the queued restore: %w", err)
	}
	if active == nil {
		return restoreSource{}, nil
	}
	return active.source(), nil
}

// activeRestoreJob reads the backup_restore admin job queued or running
// now from jobs.
func activeRestoreJob(jobs *adminjob.Repository) func(context.Context) (*RestoreRequest, error) {
	return func(ctx context.Context) (*RestoreRequest, error) {
		job, err := jobs.GetActiveByType(ctx, adminjob.JobTypeBackupRestore)
		if errors.Is(err, adminjob.ErrJobNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var req RestoreRequest
		if err := json.Unmarshal(job.RequestPayload, &req); err != nil {
			return nil, fmt.Errorf("reading the active restore job: %w", err)
		}
		return &req, nil
	}
}

// InvalidRestoreSetError is a restore set that failed the reader's checks:
// damaged, truncated, or not written by Silo.
type InvalidRestoreSetError struct{ Err error }

func (e *InvalidRestoreSetError) Error() string { return e.Err.Error() }
func (e *InvalidRestoreSetError) Unwrap() error { return e.Err }

// SelectionError is a restore request the server will not queue.
type SelectionError struct{ Message string }

func (e *SelectionError) Error() string { return e.Message }

// SelectiveReport is a restore's outcome per item, kept as the job's result.
// It is written in the same transaction as each item, so it always shows
// what committed, even after an interruption.
type SelectiveReport struct {
	BackupID              string `json:"backup_id"`
	UploadID              string `json:"upload_id,omitempty"`
	Digest                string `json:"digest"`
	BeforeRestoreBackupID string `json:"before_restore_backup_id,omitempty"`
	// LibraryMap maps each backup library id to the library it is on this
	// server, restored or matched. Later sections remap through it.
	LibraryMap map[string]int `json:"library_map"`
	Items      []ReportItem   `json:"items"`
	Counts     map[string]int `json:"counts"`
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
	Error      string         `json:"error,omitempty"`
	// ErrorCode classifies Error for clients: one of the RestoreError*
	// codes.
	ErrorCode string `json:"error_code,omitempty"`
}

// Codes a restore report gives the error that stopped it.
const (
	RestoreErrorSetChanged          = "restore_set_changed"
	RestoreErrorBusy                = "busy"
	RestoreErrorBeforeRestoreBackup = "before_restore_backup_failed"
	RestoreErrorFailed              = "failed"
)

// restoreErrorCode classifies the error that stopped a restore.
func restoreErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrDigestMismatch):
		return RestoreErrorSetChanged
	case errors.Is(err, ErrBusy):
		return RestoreErrorBusy
	case errors.Is(err, errBeforeRestoreBackup):
		return RestoreErrorBeforeRestoreBackup
	}
	return RestoreErrorFailed
}

// errBeforeRestoreBackup marks a restore stopped because its before-restore
// backup failed.
var errBeforeRestoreBackup = errors.New("the backup taken before restoring failed, so nothing was restored")

// ReportItem is one item's outcome.
type ReportItem struct {
	Section string `json:"section"`
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Outcome string `json:"outcome"`
	// Reason is a code for a left-out item, Message the sentence to show,
	// and Error a failed item's error.
	Reason          string   `json:"reason,omitempty"`
	Message         string   `json:"message,omitempty"`
	Error           string   `json:"error,omitempty"`
	RestartRequired bool     `json:"restart_required,omitempty"`
	RestartKeys     []string `json:"restart_keys,omitempty"`
	Notes           []string `json:"notes,omitempty"`
	MissingBlobs    []string `json:"missing_blobs,omitempty"`
	// Account is a users item's outcome per profile.
	Account *ReportAccount `json:"account,omitempty"`
	// Settings is what the restore did with each setting of a settings page it
	// restored, cleared or left out, so a client can say it in its own language.
	Settings []ReportSetting `json:"settings,omitempty"`
}

// ReportSetting is one setting of a settings page a restore ran:
// SettingRestored, SettingCleared, or the status it was left out with.
type ReportSetting struct {
	Key    string `json:"key"`
	Status string `json:"status"`
}
