// Package themesongs discovers and serves user-managed detail-page audio.
package themesongs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/playback"
)

var (
	ErrNotFound    = errors.New("theme not found")
	ErrUnavailable = errors.New("theme audio is unavailable on this node")
	ErrGrant       = errors.New("invalid theme playback grant")
)

const containerMP3 = "mp3"

const (
	GrantLifetime = 5 * time.Minute
	// GrantBucket aligns original theme audio grant issuance so repeated
	// detail-page loads within a window emit the exact same URL and hit client
	// HTTP caches instead of busting them with a fresh per-request JWT.
	// Remaining lifetime stays at least GrantLifetime and extra lifetime is
	// bounded to GrantBucket (matching artworkurl.SignFor).
	GrantBucket = GrantLifetime
)

// OwnerDirectory recognizes local theme filenames without inspecting the disk.
// It is also used for removal events, after the audio file has disappeared.
func OwnerDirectory(path string) (string, bool) {
	if Container(path) == "" {
		return "", false
	}
	dir := filepath.Dir(path)
	if strings.EqualFold(filepath.Base(dir), "theme-music") {
		return filepath.Dir(dir), true
	}
	if strings.EqualFold(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "theme") {
		return dir, true
	}
	return "", false
}

type Song struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	DurationSeconds int    `json:"duration_seconds"`
	Container       string `json:"container"`
}

type Set struct {
	OwnerID string `json:"owner_id"`
	Items   []Song `json:"items"`
}

// File is private catalog state. Paths never appear in a client document or grant.
type File struct {
	Song
	AudioCodec    string
	AudioChannels int
	BitrateKbps   int
	SampleRate    int
	FolderID      int
	OwnerPath     string
	OwnerType     string // Resolved catalog type; not persisted with the file probe.
	Path          string
	Size          int64
	Modified      time.Time
}

type Store interface {
	Resolve(context.Context, string, bool, catalog.AccessFilter) (string, []File, error)
}

// Item is a catalog item that can own themes: a movie, series, season (stored
// or synthetic), or episode. SeriesID is the item itself for a movie or
// series; SeasonID is an episode's stored season, empty for a synthetic one.
type Item struct {
	ID, Type, SeriesID, SeasonID string
	SeasonNumber                 int
}

// itemStore is the optional Store form for an item the caller already looked
// up and authorized. A store without it resolves the item by ID instead.
type itemStore interface {
	ResolveItem(context.Context, Item, bool, catalog.AccessFilter) (string, []File, error)
}

type Identity struct {
	UserID         int    `json:"user_id"`
	ProfileID      string `json:"profile_id"`
	SessionID      string `json:"session_id"`
	PolicyRevision int64  `json:"policy_revision"`
}

type Grant struct {
	Identity
	OwnerID  string `json:"owner_id"`
	ThemeID  string `json:"theme_id"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
	// Delivery is derived from the audience on validation, never trusted from
	// the payload: a converted grant carries its own audience so an API that
	// predates conversion rejects it instead of serving the original bytes.
	Delivery Delivery `json:"-"`
	jwt.RegisteredClaims
}

const (
	grantAudienceOriginal  = "theme-audio"
	grantAudienceConverted = "theme-audio-aac"
)

func grantAudience(delivery Delivery) string {
	if delivery == DeliveryConverted {
		return grantAudienceConverted
	}
	return grantAudienceOriginal
}

type Service struct {
	Store Store
	key   []byte
}

func NewService(store Store, secret string) *Service {
	var key []byte
	if secret != "" {
		digest := sha256.Sum256([]byte("silo.theme-audio.v2\x00" + secret))
		key = digest[:]
	}
	return &Service{Store: store, key: key}
}

// Discover lists the themes of an item the caller has already authorized
// under filter, as item detail has, so the item is not looked up again.
func (s *Service) Discover(ctx context.Context, item Item, inherit bool, filter catalog.AccessFilter) (Set, error) {
	var owner string
	var files []File
	var err error
	if store, ok := s.Store.(itemStore); ok {
		owner, files, err = store.ResolveItem(ctx, item, inherit, filter)
	} else {
		owner, files, err = s.Store.Resolve(ctx, item.ID, inherit, filter)
	}
	set := Set{OwnerID: owner, Items: []Song{}}
	for _, file := range files {
		set.Items = append(set.Items, file.Song)
	}
	return set, err
}

func (s *Service) Select(ctx context.Context, owner, id string, filter catalog.AccessFilter) (File, error) {
	resolved, files, err := s.Store.Resolve(ctx, owner, false, filter)
	if err != nil {
		return File{}, err
	}
	if resolved == owner {
		for _, file := range files {
			if file.ID == id {
				return file, nil
			}
		}
	}
	return File{}, ErrNotFound
}

// Expiry is when a theme credential issued now must end: the grant lifetime,
// cut short by the login session that authorized it. Routed proxy tokens use
// the same bound as the API grant.
func Expiry(now, accessExpiry time.Time) (time.Time, error) {
	expires := now.Add(GrantLifetime)
	if !accessExpiry.IsZero() && accessExpiry.Before(expires) {
		expires = accessExpiry
	}
	if !expires.After(now) {
		return time.Time{}, ErrGrant
	}
	return expires, nil
}

// Mint signs an API-served grant for a file the caller already selected under
// the viewer's access filter. It does not touch the disk: an API node serving
// the grant opens the file itself, and a routed theme never reaches it.
// Original theme grants bucket iat/exp to GrantBucket so repeated detail loads
// emit a stable URL that hits client caches.
func (s *Service) Mint(identity Identity, owner string, file File, delivery Delivery, accessExpiry time.Time) (string, time.Time, error) {
	return s.mintAt(time.Now(), identity, owner, file, delivery, accessExpiry)
}

func grantWindow(now, accessExpiry time.Time, delivery Delivery) (time.Time, time.Time, error) {
	if delivery != DeliveryOriginal {
		expires, err := Expiry(now, accessExpiry)
		return now, expires, err
	}
	issuedAt := now.UTC().Truncate(GrantBucket)
	expires := issuedAt.Add(GrantBucket + GrantLifetime)
	if !accessExpiry.IsZero() && accessExpiry.Before(expires) {
		expires = accessExpiry
	}
	if !expires.After(now) {
		return time.Time{}, time.Time{}, ErrGrant
	}
	return issuedAt, expires, nil
}

func (s *Service) mintAt(now time.Time, identity Identity, owner string, file File, delivery Delivery, accessExpiry time.Time) (string, time.Time, error) {
	if len(s.key) == 0 || identity.UserID <= 0 || identity.ProfileID == "" || identity.SessionID == "" || file.ID == "" {
		return "", time.Time{}, ErrGrant
	}
	issuedAt, expires, err := grantWindow(now, accessExpiry, delivery)
	if err != nil {
		return "", time.Time{}, err
	}
	grant := Grant{Identity: identity, OwnerID: owner, ThemeID: file.ID, Size: file.Size, Modified: file.Modified.UnixNano(), RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{grantAudience(delivery)}, ExpiresAt: jwt.NewNumericDate(expires), IssuedAt: jwt.NewNumericDate(issuedAt)}}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, grant).SignedString(s.key)
	return token, expires, err
}

func (s *Service) Validate(token, owner, id string) (*Grant, error) {
	if len(s.key) == 0 || token == "" {
		return nil, ErrGrant
	}
	var grant Grant
	parsed, err := jwt.ParseWithClaims(token, &grant, func(_ *jwt.Token) (any, error) { return s.key, nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid || grant.OwnerID != owner || grant.ThemeID != id || grant.UserID <= 0 || grant.ProfileID == "" || grant.SessionID == "" || len(grant.Audience) != 1 {
		return nil, ErrGrant
	}
	switch grant.Audience[0] {
	case grantAudienceOriginal:
		grant.Delivery = DeliveryOriginal
	case grantAudienceConverted:
		grant.Delivery = DeliveryConverted
	default:
		return nil, ErrGrant
	}
	return &grant, nil
}

// Open confines delivery to the discovered directory, including symlink races,
// and refuses a replacement file until a scan and a new grant describe it.
func Open(file File) (*os.File, error) {
	rel, err := filepath.Rel(file.OwnerPath, file.Path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, ErrUnavailable
	}
	// Both paths are fspath-encoded; the encoding never produces a separator,
	// so rel decodes to the real relative name.
	root, err := os.OpenRoot(fspath.Decode(file.OwnerPath))
	if err != nil {
		return nil, ErrUnavailable
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(fspath.Decode(rel))
	if err != nil {
		return nil, ErrUnavailable
	}
	info, err := f.Stat()
	if err != nil || !matches(info, file.Size, file.Modified) {
		_ = f.Close()
		return nil, ErrUnavailable
	}
	return f, nil
}

func Serve(w http.ResponseWriter, r *http.Request, file File, f *os.File) {
	serveOriginal(w, r, file.ID, file.Container, file.Title, file.Size, file.Modified, f)
}

func serveOriginal(w http.ResponseWriter, r *http.Request, id, container, name string, size int64, modified time.Time, f *os.File) {
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", ContentType(container))
	w.Header().Set("ETag", fmt.Sprintf(`"theme-%s-%d-%d"`, id, size, modified.UnixNano()))
	http.ServeContent(httpstream.NewRollingDeadlineWriter(w), r, name, modified, f)
}

// ServeFile serves an original theme on a worker from its signed path. The
// token froze the size and modification time the API selected, so a file
// replaced since then is refused until a scan and a new token describe it,
// matching Open on the API.
func ServeFile(w http.ResponseWriter, r *http.Request, id, path string, size int64, modified time.Time) {
	container := Container(path)
	if container == "" || !filepath.IsAbs(path) {
		http.Error(w, "theme audio unavailable", http.StatusNotFound)
		return
	}
	f, err := fspath.Open(path)
	if err != nil {
		http.Error(w, "theme audio unavailable", http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !matches(info, size, modified) {
		http.Error(w, "theme audio changed", http.StatusNotFound)
		return
	}
	serveOriginal(w, r, id, container, filepath.Base(path), size, modified, f)
}

// Unchanged reports whether path is still the regular file a token described:
// same size and modification time at the catalog's microsecond precision.
func Unchanged(path string, size int64, modified time.Time) bool {
	if !filepath.IsAbs(path) || Container(path) == "" {
		return false
	}
	info, err := fspath.Stat(path)
	return err == nil && matches(info, size, modified)
}

func matches(info os.FileInfo, size int64, modified time.Time) bool {
	return info.Mode().IsRegular() && info.Size() == size && info.ModTime().Truncate(time.Microsecond).Equal(modified)
}

// ServeConverted streams path as progressive AAC in audio-only fragmented MP4,
// the audio-only remux recipe video uses. The output has no length and no byte
// ranges. HEAD answers with headers only so a probe never starts FFmpeg.
func ServeConverted(w http.ResponseWriter, r *http.Request, path string, conversion Conversion, seekSeconds float64, ffmpegPath string) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", ConvertedContentType)
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = playback.ServeRemuxWithOptions(w, r, path, containerMP4, seekSeconds, true, -1, 0, playback.RemuxServeOptions{
		FFmpegPath:             ffmpegPath,
		ContentType:            ConvertedContentType,
		AudioOnly:              true,
		SourceAudioChannels:    conversion.SourceChannels,
		TargetAudioChannels:    conversion.Channels,
		TargetAudioBitrateKbps: conversion.BitrateKbps,
	})
}

func ContentType(container string) string {
	return playback.MimeFromExtension("theme." + container)
}

func Container(path string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	switch ext {
	case containerMP3, containerM4A, containerM4B, containerFLAC, containerOGG, containerOpus, containerWAV, CodecAAC:
		return ext
	default:
		return ""
	}
}

func NumericID(id string) (int64, bool) {
	n, err := strconv.ParseInt(id, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}
