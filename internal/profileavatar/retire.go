package profileavatar

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	// retireAfter is how long a replaced version keeps its files, counted from
	// the database time its retirement marker records. It outlasts the 72 h
	// window a link to a versioned image stays valid for.
	retireAfter = 80 * time.Hour
	// passBound bounds one retention pass.
	passBound = 15 * time.Second
	// markerReadBound is the most a marker read takes; a longer body is not a
	// marker this package wrote.
	markerReadBound = 64
	// legacySet names the flat original.webp and w256.webp pair that uploads
	// made before images were versioned.
	legacySet = "legacy"
)

// profilePrefix is the key prefix of one profile's avatar files, without a
// trailing slash.
func profilePrefix(userID int, profileID string) string {
	return artworkkey.AvatarPrefix + strconv.Itoa(userID) + "/" + profileID
}

// markerPath is the retirement marker of one set of files under prefix:
// <prefix>/retired/<64 hex revision> or <prefix>/retired/legacy.
func markerPath(prefix, name string) string { return prefix + "/retired/" + name }

// setName names the set of files an avatar image key belongs to: its revision,
// or "legacy" for a flat key.
func setName(parts artworkkey.AvatarKeyParts) string {
	if parts.Revision == "" {
		return legacySet
	}
	return parts.Revision
}

// isMarkerName reports whether name is one of the two forms a marker takes.
func isMarkerName(name string) bool {
	if name == legacySet {
		return true
	}
	if len(name) != 64 {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// refSet reads an upload reference as an avatar image key. A reference that
// is not one (a preset, an empty one, a foreign key) reports false and is
// treated as legacy or foreign, never as an error.
func refSet(ref string) (artworkkey.AvatarKeyParts, bool) {
	key, ok := strings.CutPrefix(strings.TrimSpace(ref), userstore.AvatarUploadPrefix)
	if !ok {
		return artworkkey.AvatarKeyParts{}, false
	}
	return artworkkey.ParseAvatarKey(key)
}

// publishMarkerKeys are the markers an upload deletes before it writes its
// files: the new revision's, so a version uploaded again is not retired while
// it is current, and the displaced version's, so the pass marks it afresh
// instead of finding an old mark from when it was last current. A displaced
// ref that names another account or profile contributes no key.
func publishMarkerKeys(userID int, profileID, revision, displacedRef string) []string {
	prefix := profilePrefix(userID, profileID)
	keys := []string{markerPath(prefix, revision)}
	if parts, ok := refSet(displacedRef); ok && parts.UserID == userID && parts.ProfileID == profileID {
		if key := markerPath(prefix, setName(parts)); !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

type markerState int

const (
	markerMissing markerState = iota
	markerInvalid
	markerUnreadable
	markerValid
)

// readMarker reads a marker with a 64-byte bound.
func readMarker(ctx context.Context, store blobstore.Store, key string) (time.Time, markerState) {
	body, _, err := store.Get(ctx, key)
	if errors.Is(err, blobstore.ErrNotFound) {
		return time.Time{}, markerMissing
	}
	if err != nil {
		return time.Time{}, markerUnreadable
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, markerReadBound+1))
	if err != nil {
		return time.Time{}, markerUnreadable
	}
	if len(data) > markerReadBound {
		return time.Time{}, markerInvalid
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}, markerInvalid
	}
	return at, markerValid
}

// retire is the retention pass for one profile after an upload: it keeps the
// current version, marks the displaced one, and deletes versions whose mark is
// 80 hours old. now is the database's time, never the node's. check runs
// inside every write and every delete, after the store's own wait and just
// before the request is sent; a failed check stops the pass, as does ctx
// ending, and what the pass already did stays done. The current set is never
// deleted. A marker is deleted only after its images are gone. A marker that
// cannot be read leaves its set alone.
func retire(ctx context.Context, store blobstore.Store, prefix, currentRef, displacedRef string, now time.Time, check func(context.Context) error) {
	log := slog.With("component", "profileavatar", "prefix", prefix)
	current, ok := refSet(currentRef)
	if !ok || profilePrefix(current.UserID, current.ProfileID) != prefix {
		log.WarnContext(ctx, "profile avatar pass skipped: the current reference is not an avatar of this profile")
		return
	}
	r := &retirement{
		store: store, prefix: prefix, now: now, check: check, log: log,
		current: setName(current),
		images:  map[string][]string{},
		markers: map[string]bool{},
	}
	if displaced, ok := refSet(displacedRef); ok && profilePrefix(displaced.UserID, displaced.ProfileID) == prefix {
		r.displaced = setName(displaced)
	}
	if !r.scan(ctx) {
		return
	}
	// The current set is kept: its marker, if any, is a leftover.
	r.clearCurrentMarker(ctx)
	if r.stopped(ctx) {
		return
	}
	// The displaced set is marked every upload, with this pass's time.
	r.markDisplaced(ctx)
	if r.stopped(ctx) {
		return
	}
	others, orphans := r.candidates()
	for _, name := range others {
		if r.stopped(ctx) {
			return
		}
		r.expire(ctx, name)
	}
	for _, name := range orphans {
		if r.stopped(ctx) {
			return
		}
		r.dropOrphan(ctx, name)
	}
}

// retirement is one retention pass over one profile's prefix.
type retirement struct {
	store  blobstore.Store
	prefix string
	now    time.Time
	check  func(context.Context) error
	log    *slog.Logger
	// lost is the error of the first failed check; once set the pass stops.
	lost error
	// current and displaced name the sets of the profile's current and
	// displaced references; displaced is empty when there is none.
	current, displaced string
	// images lists each set's image keys; markers holds the names of the
	// markers found.
	images  map[string][]string
	markers map[string]bool
}

// guarded is the check every write and delete runs, remembering its failure.
func (r *retirement) guarded(ctx context.Context) error {
	if err := r.check(ctx); err != nil {
		r.lost = err
		return err
	}
	return nil
}

func (r *retirement) stopped(ctx context.Context) bool { return r.lost != nil || ctx.Err() != nil }

// failed reports whether err is a failure worth a warning: a failed check is
// already the reason the pass stopped.
func (r *retirement) failed(err error) bool { return err != nil && r.lost == nil }

// remove deletes exactly keys, checked.
func (r *retirement) remove(ctx context.Context, keys ...string) error {
	_, err := blobstore.DeleteChecked(ctx, r.store, keys, r.guarded)
	return err
}

// mark writes the set's marker with the pass's time, checked.
func (r *retirement) mark(ctx context.Context, name string) {
	if err := blobstore.PutChecked(ctx, r.store, markerPath(r.prefix, name), []byte(r.now.UTC().Format(time.RFC3339)), r.guarded); r.failed(err) {
		r.log.WarnContext(ctx, "profile avatar pass: writing a marker failed", "error", err)
	}
}

// scan lists the prefix and groups its keys: image keys by set, markers by name.
// Anything else is left alone. It reports false when the listing failed.
func (r *retirement) scan(ctx context.Context) bool {
	objects, _, err := r.store.List(ctx, r.prefix, "", 0)
	if err != nil {
		r.log.WarnContext(ctx, "profile avatar pass: listing failed", "error", err)
		return false
	}
	for _, object := range objects {
		if parts, ok := artworkkey.ParseAvatarKey(object.Key); ok && profilePrefix(parts.UserID, parts.ProfileID) == r.prefix {
			r.images[setName(parts)] = append(r.images[setName(parts)], object.Key)
		} else if name, ok := strings.CutPrefix(object.Key, r.prefix+"/retired/"); ok && isMarkerName(name) {
			r.markers[name] = true
		}
	}
	return true
}

func (r *retirement) clearCurrentMarker(ctx context.Context) {
	if !r.markers[r.current] {
		return
	}
	if err := r.remove(ctx, markerPath(r.prefix, r.current)); r.failed(err) {
		r.log.WarnContext(ctx, "profile avatar pass: clearing the current marker failed", "error", err)
	}
}

func (r *retirement) markDisplaced(ctx context.Context) {
	if r.displaced != "" && r.displaced != r.current {
		r.mark(ctx, r.displaced)
	}
}

// candidates are the sets other than the current and displaced ones that still
// have images, and the markers of sets with no images left, each sorted.
func (r *retirement) candidates() (others, orphans []string) {
	for name := range r.images {
		if name != r.current && name != r.displaced {
			others = append(others, name)
		}
	}
	for name := range r.markers {
		if _, hasImages := r.images[name]; !hasImages && name != r.current && name != r.displaced {
			orphans = append(orphans, name)
		}
	}
	slices.Sort(others)
	slices.Sort(orphans)
	return others, orphans
}

// expire acts on one other set from its marker, read just before acting: an
// unmarked set is marked, an unreadable marker leaves the set alone, and a
// set marked 80 hours ago or more loses its images, then its marker.
func (r *retirement) expire(ctx context.Context, name string) {
	at, state := readMarker(ctx, r.store, markerPath(r.prefix, name))
	switch state {
	case markerUnreadable:
		return
	case markerMissing, markerInvalid:
		r.mark(ctx, name)
		return
	case markerValid:
	}
	if at.After(r.now.Add(-retireAfter)) {
		return
	}
	if err := r.remove(ctx, r.images[name]...); err != nil {
		if r.failed(err) {
			r.log.WarnContext(ctx, "profile avatar pass: deleting an expired version failed", "error", err)
		}
		return
	}
	if r.stopped(ctx) {
		return
	}
	if err := r.remove(ctx, markerPath(r.prefix, name)); r.failed(err) {
		r.log.WarnContext(ctx, "profile avatar pass: deleting a marker failed", "error", err)
	}
}

// dropOrphan deletes the marker of a set with no images once it is 80 hours old.
func (r *retirement) dropOrphan(ctx context.Context, name string) {
	at, state := readMarker(ctx, r.store, markerPath(r.prefix, name))
	if state != markerValid || at.After(r.now.Add(-retireAfter)) {
		return
	}
	if err := r.remove(ctx, markerPath(r.prefix, name)); r.failed(err) {
		r.log.WarnContext(ctx, "profile avatar pass: deleting an orphan marker failed", "error", err)
	}
}
