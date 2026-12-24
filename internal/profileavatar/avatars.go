// Package profileavatar owns the stored images of uploaded profile avatars:
// the per-account lock every avatar write holds, the versioned upload, the
// retention pass that retires replaced versions, and the removal of an
// account's or profile's files.
//
// An avatar lives under profile-avatars/<user>/<profile>/<revision>/ as an
// original.webp and a w256.webp, where the revision is the hash of the
// encoded bytes. Every write that creates, replaces or deletes those files
// takes the account's PostgreSQL advisory lock first, so two writers on one
// account never interleave and a write cannot land after the account or
// profile is gone.
package profileavatar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Default bounds for waiting on the lock and for holding it.
const (
	defaultLockWait  = 30 * time.Second
	defaultHeldBound = 60 * time.Second
	// defaultLegacyTTL is the link lifetime of an avatar key whose bytes can
	// change (a legacy flat key).
	defaultLegacyTTL = 15 * time.Minute
)

// The sources URL reports.
const (
	sourceNone   = "none"
	sourcePreset = "preset"
	sourceUpload = "upload"
)

// Config wires an Avatars.
type Config struct {
	// Store holds the avatar images. Nil disables uploads and the lock.
	Store blobstore.Store
	// DB is the pool the advisory lock and the bound user store run on.
	DB *pgxpool.Pool
	// Users opens user stores; when it can bind a store to the lock's
	// connection (userstore.SessionBinder) the avatar's own SQL runs there.
	Users userstore.UserStoreProvider
	// Resolver turns an image key into a link.
	Resolver artworkurl.Resolver
	// Presets signs links to the bundled pictures. Nil links to the public
	// static file instead.
	Presets *PresetImages
	// LegacyTTL is the link lifetime of a legacy key. Zero takes 15 minutes.
	LegacyTTL time.Duration
	// LockWait bounds the wait for the lock and HeldBound the time a write
	// holds it once taken; a profile or account delete holds it until its row
	// delete ends, and HeldBound then bounds the file removal. Zero takes 30
	// seconds and 60 seconds.
	LockWait, HeldBound time.Duration
}

// Avatars is the avatar service. A nil *Avatars and one built without a store
// are both disabled; Enabled, URL, WithLock and WithUploadLock are safe on
// either.
type Avatars struct {
	store     blobstore.Store
	db        *pgxpool.Pool
	users     userstore.UserStoreProvider
	resolver  artworkurl.Resolver
	presets   *PresetImages
	legacyTTL time.Duration
	lockWait  time.Duration
	heldBound time.Duration
}

// New builds an Avatars from cfg.
func New(cfg Config) *Avatars {
	a := &Avatars{
		store:     cfg.Store,
		db:        cfg.DB,
		users:     cfg.Users,
		resolver:  cfg.Resolver,
		presets:   cfg.Presets,
		legacyTTL: cfg.LegacyTTL,
		lockWait:  cfg.LockWait,
		heldBound: cfg.HeldBound,
	}
	if a.legacyTTL <= 0 {
		a.legacyTTL = defaultLegacyTTL
	}
	if a.lockWait <= 0 {
		a.lockWait = defaultLockWait
	}
	if a.heldBound <= 0 {
		a.heldBound = defaultHeldBound
	}
	return a
}

// Enabled reports whether an avatar store is configured.
func (a *Avatars) Enabled() bool { return a != nil && a.store != nil }

// StoredHash identifies the stored bytes of an upload that predates source hashes.
func (a *Avatars) StoredHash(ctx context.Context, ref string) (string, error) {
	key := strings.TrimPrefix(strings.TrimSpace(ref), userstore.AvatarUploadPrefix)
	body, _, err := a.store.Get(ctx, key)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, body); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// RecordIdentity records the avatar store's storage identity now, as its first
// write would, so a write that holds a database connection never needs a
// second one for the settings row. A caller runs it before taking the lock.
func (a *Avatars) RecordIdentity(ctx context.Context) error {
	if !a.Enabled() {
		return nil
	}
	return blobstore.RecordIdentity(ctx, a.store)
}

// URL resolves a profile's avatar reference to its source ("none", "preset"
// or "upload") and a link. A preset links to its bundled image, signed; an upload
// links to its 256 px image, through the resolver, for the lifetime its key
// allows: the resolver's default for a versioned key, whose bytes never
// change, and LegacyTTL for a legacy flat key.
func (a *Avatars) URL(ctx context.Context, ref string) (source, url string) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return sourceNone, ""
	}
	if strings.HasPrefix(trimmed, userstore.AvatarUploadPrefix) {
		if !a.Enabled() {
			return sourceUpload, ""
		}
		displayKey := userstore.AvatarDisplayKey(strings.TrimPrefix(trimmed, userstore.AvatarUploadPrefix))
		ttl := a.legacyTTL
		if parts, ok := artworkkey.ParseAvatarKey(displayKey); ok && parts.Revision != "" {
			ttl = 0
		}
		if resolved, ok := artworkurl.ResolveURLFor(ctx, a.resolver, displayKey, ttl); ok {
			return sourceUpload, resolved.URL
		}
		return sourceUpload, ""
	}
	if path := PresetURL(trimmed); path != "" {
		if a != nil {
			if signed := a.presets.URL(trimmed); signed != "" {
				return sourcePreset, signed
			}
		}
		return sourcePreset, path
	}
	return sourceNone, ""
}
