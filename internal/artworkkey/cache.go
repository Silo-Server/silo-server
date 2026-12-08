package artworkkey

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The caching policy of cached artwork. Every signer, every writer of an image
// object and every route that serves one reads these values and the two
// classifiers below, so a rule changes in one place.
//
// A URL for a key whose bytes never change at that name stays the same for a
// Window, and works for a Grace after the Window ends. Every other URL is
// stable for a Short bucket. A Cache-Control value tells a client or a shared
// cache how long to keep the bytes; the URL lifetime only limits cold reads at
// the origin.
const (
	// Window is how long a URL for an unchanging key stays the same.
	Window = 72 * time.Hour
	// DefaultGrace is how long a URL works after its Window ends: the default
	// of s3.metadata_presign_expiry, which every install is seeded with, and
	// the most a link held for the Window is signed with (WindowGrace).
	DefaultGrace = 4 * time.Hour
	// Short is the issuance bucket of every URL that is not held for a Window.
	Short = 15 * time.Minute
	// ReplacedRetention is how long replaced art stays in storage: every link
	// to it has expired by then.
	ReplacedRetention = Window + DefaultGrace

	// CacheMonth is the header of art any cache may keep: catalog art, new
	// admin collection uploads, chapter and marker thumbnails and trickplay
	// sheets.
	CacheMonth = "public, max-age=2592000, immutable"
	// CacheWeek is the header of art only the requesting client may keep: new
	// personal collection uploads.
	CacheWeek = "private, max-age=604800, immutable"
)

// Storage namespaces of the producers whose keys the policy reads.
const (
	AvatarPrefix              = "profile-avatars/"
	CollectionImagePrefix     = "collection-images/"
	UserCollectionImagePrefix = "user-collection-images/"
	LibraryPosterPrefix       = "library-posters/"
	ChapterImagePrefix        = "chapter-images/"
	TrickplayPrefix           = "trickplay/"
)

// WindowGrace is the Grace a link held for window is signed with. A link held
// for the Window works for at most ReplacedRetention after its Window starts,
// so replaced art is still stored while any link to it works: a Grace above
// ReplacedRetention - Window (the default, 4 hours) is cut to that. Any other
// window keeps its Grace. A Cloudflare token link does not use it: the token
// lifetime fixes how long such a link works.
func WindowGrace(window, grace time.Duration) time.Duration {
	if window != Window {
		return grace
	}
	return min(grace, ReplacedRetention-Window)
}

// sha256Hex is the length of the encoded-bytes revision content-addressed
// artwork carries in its file name.
const sha256Hex = 64

// Variants of a collection upload, by image type. They are the widths the
// collection handlers generate (collection_artwork.go), not the catalog ladder.
var (
	collectionPosterVariants   = []string{OriginalVariant, "w500", "w300"}
	collectionBackdropVariants = []string{OriginalVariant, "w1280", "w300"}
)

// CacheControl returns the Cache-Control value for the object at key, or ""
// when the key gets no long header. It decides from the key alone: a key under
// blobstore.UnservedNamespaces is excluded where the header is written or
// signed, not here.
//
// The private namespaces are checked first and each falls back to "", never to
// the public value, so a malformed key under one of them is not cacheable by a
// shared cache.
func CacheControl(key string) string {
	switch {
	case strings.HasPrefix(key, AvatarPrefix):
		// An avatar is overwritten at one name and gets no long header.
		return ""
	case strings.HasPrefix(key, ChapterImagePrefix):
		if _, digest, ok := ChapterImageKey(key); ok && digest {
			return CacheMonth
		}
		return ""
	case strings.HasPrefix(key, TrickplayPrefix):
		if IsTrickplaySheetKey(key) {
			return CacheMonth
		}
		return ""
	case strings.HasPrefix(key, UserCollectionImagePrefix):
		if isCollectionUpload(key, UserCollectionImagePrefix, false) {
			return CacheWeek
		}
		return ""
	case strings.HasPrefix(key, CollectionImagePrefix):
		if isCollectionUpload(key, CollectionImagePrefix, true) {
			return CacheMonth
		}
		return ""
	case strings.HasPrefix(key, LibraryPosterPrefix):
		return ""
	}
	if isCatalogKey(key) {
		return CacheMonth
	}
	return ""
}

// URLWindow returns how long a URL for key stays the same: Window for a key
// whose bytes never change at that name (a dotted revision, or a chapter or
// marker digest directory), 0 under library-posters/, which a writer
// overwrites at one key, and Short for every other key.
func URLWindow(key string) time.Duration {
	if strings.HasPrefix(key, LibraryPosterPrefix) {
		return 0
	}
	if Revision(key) != "" {
		return Window
	}
	if _, digest, ok := ChapterImageKey(key); ok && digest {
		return Window
	}
	return Short
}

// ChapterImageKey reads a chapter thumbnail key,
// chapter-images/{file_id}/{chapter_index}-{sha256}/w{width}.webp, or a marker
// thumbnail key, chapter-images/{file_id}/marker-{sha256}-{sha256}/w{width}.webp.
// A numeric chapter-index directory from older writes, with no digest, is also
// a chapter key. It returns the media file id, and whether the directory names
// a digest, which makes the bytes at that key unchangeable.
func ChapterImageKey(key string) (fileID int, digest bool, ok bool) {
	rest, ok := strings.CutPrefix(key, ChapterImagePrefix)
	if !ok {
		return 0, false, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return 0, false, false
	}
	if !canonicalNumber(parts[0], false) {
		return 0, false, false
	}
	fileID, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, false, false
	}
	digest, ok = chapterIndexDirectory(parts[1])
	if !ok {
		return 0, false, false
	}
	width, ok := strings.CutSuffix(parts[2], ".webp")
	if !ok {
		return 0, false, false
	}
	width, ok = strings.CutPrefix(width, "w")
	if !ok || !canonicalNumber(width, false) {
		return 0, false, false
	}
	return fileID, digest, true
}

// chapterIndexDirectory reads the directory below a file's chapter images:
// {index}, {index}-{sha256} or marker-{sha256}-{sha256}.
func chapterIndexDirectory(value string) (digest, ok bool) {
	if strings.HasPrefix(value, "marker-") {
		parts := strings.Split(value, "-")
		return true, len(parts) == 3 && lowerHexDigest(parts[1]) && lowerHexDigest(parts[2])
	}
	index, hash, hashed := strings.Cut(value, "-")
	if !canonicalNumber(index, true) {
		return false, false
	}
	if !hashed {
		return false, true
	}
	return true, lowerHexDigest(hash)
}

// IsTrickplaySheetKey reports whether key is a trickplay sheet,
// trickplay/{file}/{revision}/{index}.{revision}.jpg, with canonical decimal
// numbers and the same revision in the directory and the file name.
func IsTrickplaySheetKey(key string) bool {
	rest, ok := strings.CutPrefix(key, TrickplayPrefix)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !canonicalNumber(parts[0], false) || !canonicalNumber(parts[1], false) {
		return false
	}
	name, ok := strings.CutSuffix(parts[2], ".jpg")
	if !ok {
		return false
	}
	index, revision, ok := strings.Cut(name, ".")
	return ok && revision == parts[1] && canonicalNumber(index, true)
}

// isCollectionUpload reports whether key is
// {prefix}{id}/{image type}/{variant}.{64 hex}.webp, where the image type is
// poster, or also backdrop when backdrop is true.
func isCollectionUpload(key, prefix string, backdrop bool) bool {
	parts := strings.Split(strings.TrimPrefix(key, prefix), "/")
	if len(parts) != 3 || parts[0] == "" {
		return false
	}
	switch {
	case parts[1] == ImagePoster:
		return isContentAddressedName(parts[2], collectionPosterVariants)
	case backdrop && parts[1] == ImageBackdrop:
		return isContentAddressedName(parts[2], collectionBackdropVariants)
	}
	return false
}

// isContentAddressedName reports whether name is {variant}.{64 hex}.webp with
// the variant in variants.
func isContentAddressedName(name string, variants []string) bool {
	stem, ok := strings.CutSuffix(name, ".webp")
	if !ok {
		return false
	}
	variant, revision, ok := strings.Cut(stem, ".")
	if !ok || !lowerHexDigest(revision) {
		return false
	}
	return slices.Contains(variants, variant)
}

// isCatalogKey reports whether key has the structure internal/imagecache
// writes: at least five segments, a known image type as the parent directory, a
// file name {variant}.{64 hex}.{ext} whose variant belongs to that type, and a
// first segment that none of the private or special namespaces claims (the
// caller has checked those prefixes).
func isCatalogKey(key string) bool {
	segments := strings.Split(key, "/")
	if len(segments) < 5 {
		return false
	}
	for _, segment := range segments {
		if segment == "" {
			return false
		}
	}
	imageType := ImageTypeOf(key, "")
	if imageType == "" {
		return false
	}
	name := segments[len(segments)-1]
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	variant, revision, ok := strings.Cut(stem, ".")
	if !ok || !lowerHexDigest(revision) || !isExtension(ext) {
		return false
	}
	return slices.Contains(VariantNames(imageType), variant)
}

// isExtension reports whether ext is a dot and a lowercase alphanumeric
// extension.
func isExtension(ext string) bool {
	if len(ext) < 2 {
		return false
	}
	for _, c := range ext[1:] {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// canonicalNumber reports whether s is a decimal number without leading
// zeros or signs; zero itself only when allowZero.
func canonicalNumber(s string, allowZero bool) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && strconv.FormatInt(n, 10) == s && (n > 0 || (allowZero && n == 0))
}

// lowerHexDigest reports whether value is a 64-character lowercase hex digest.
func lowerHexDigest(value string) bool {
	if len(value) != sha256Hex {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
