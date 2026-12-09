package artworkkey

import (
	"crypto/sha256"
	"encoding/hex"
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
	// admin collection uploads, versioned library posters, chapter and marker
	// thumbnails and trickplay sheets.
	CacheMonth = "public, max-age=2592000, immutable"
	// CacheWeek is the header of art only the requesting client may keep: new
	// personal collection uploads and versioned profile avatars.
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
		// A versioned avatar's name carries the hash of its bytes. A legacy
		// avatar is overwritten at one name and gets no long header.
		if isVersionedAvatarKey(key) {
			return CacheWeek
		}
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
		// A versioned poster's name carries the SHA-256 of its bytes, so it is
		// content-addressed like an admin collection upload. A legacy
		// library-posters/{id}{ext} key is overwritten in place and gets no
		// long header.
		if IsLibraryPosterKey(key) {
			return CacheMonth
		}
		return ""
	}
	if isCatalogKey(key) {
		return CacheMonth
	}
	return ""
}

// URLWindow returns how long a URL for key stays the same: Window for a key
// whose bytes never change at that name (see Immutable), 0 for any other key
// under library-posters/ or profile-avatars/, which a writer overwrites at one
// key, and Short for every other key.
func URLWindow(key string) time.Duration {
	switch {
	case Immutable(key):
		return Window
	case strings.HasPrefix(key, LibraryPosterPrefix), strings.HasPrefix(key, AvatarPrefix):
		return 0
	}
	return Short
}

// Immutable reports whether the bytes at key never change at that name, so a
// URL for it may be held for a Window and a response for it may carry a long
// header. The checks run in this order:
//
//  1. A key with a scheme is a provider URL, never an object of ours.
//  2. A key under library-posters/ is immutable only in the versioned shape
//     (IsLibraryPosterKey), and a key under profile-avatars/ only in the
//     versioned shape (isVersionedAvatarKey). Those namespaces are decided
//     before the revision test because Revision returns any text after the
//     first dot of a file name, which a legacy key or a stray name under the
//     directory could carry.
//  3. A dotted revision names its content.
//  4. A chapter or marker digest directory names its content.
func Immutable(key string) bool {
	if strings.Contains(key, "://") {
		return false
	}
	if strings.HasPrefix(key, LibraryPosterPrefix) {
		return IsLibraryPosterKey(key)
	}
	if strings.HasPrefix(key, AvatarPrefix) {
		return isVersionedAvatarKey(key)
	}
	if Revision(key) != "" {
		return true
	}
	_, digest, ok := ChapterImageKey(key)
	return ok && digest
}

// ResponseCacheControl returns the Cache-Control value of a response whose
// bytes come from the object at key, for every route that serves artwork:
//
//   - a key CacheControl classifies gets its class header;
//   - any key under profile-avatars/ that is not a versioned avatar key must be
//     revalidated, whatever its name looks like;
//   - any other revisioned key never changes content, so the response may be
//     kept for the rest of the link that was issued for it, in whole seconds
//     (Unix-second differences, as the clock reads them);
//   - anything else, and a revisioned key whose link expiry is unknown (a zero
//     linkExpiresAt), must be revalidated: a mutable key keeps its URL within
//     the issuance bucket, and the ETag turns the revalidation into a 304.
func ResponseCacheControl(key string, linkExpiresAt, now time.Time) string {
	if cacheControl := CacheControl(key); cacheControl != "" {
		return cacheControl
	}
	if strings.HasPrefix(key, AvatarPrefix) {
		return "private, no-cache"
	}
	if Revision(key) != "" && !linkExpiresAt.IsZero() {
		seconds := max(linkExpiresAt.Unix()-now.Unix(), 0)
		return "private, max-age=" + strconv.FormatInt(seconds, 10) + ", immutable"
	}
	return "private, no-cache"
}

// producerPrefixes are the namespaces of the producers whose keys the policy
// reads. Each has its own writer and its own rules for replaced objects.
var producerPrefixes = []string{
	AvatarPrefix, CollectionImagePrefix, UserCollectionImagePrefix,
	LibraryPosterPrefix, ChapterImagePrefix, TrickplayPrefix,
}

// Repairable reports whether the shape of key allows a repair of its revision:
// it has a dotted revision, no scheme, and a first segment that is none of the
// producer namespaces. It tests the key's shape only. The repair queue still
// decides from the row's source whether a fetch is possible, and skips sources
// with nothing to fetch again, such as admin uploads under local/.
func Repairable(key string) bool {
	if strings.Contains(key, "://") || Revision(key) == "" {
		return false
	}
	for _, prefix := range producerPrefixes {
		if strings.HasPrefix(key, prefix) {
			return false
		}
	}
	return true
}

// libraryPosterExtensions are the file extensions of a stored library poster.
// Uploads are stored as WebP; .jpg and .png name posters stored as uploaded
// before that.
var libraryPosterExtensions = []string{".jpg", ".png", ".webp"}

// LibraryPosterKey returns the key of a library poster upload:
// library-posters/{id}/poster/original.{sum}{ext}, where sum is the lowercase
// hex SHA-256 of the stored bytes and ext is one of libraryPosterExtensions.
func LibraryPosterKey(libraryID int, sum, ext string) string {
	return Original(LibraryPosterPrefix+strconv.Itoa(libraryID)+"/"+ImagePoster, sum, ext)
}

// LibraryPosterKeyFor returns the LibraryPosterKey of a poster's stored bytes.
func LibraryPosterKeyFor(libraryID int, data []byte, ext string) string {
	sum := sha256.Sum256(data)
	return LibraryPosterKey(libraryID, hex.EncodeToString(sum[:]), ext)
}

// LegacyLibraryPosterKey returns the name uploads gave library libraryID's
// poster before they were versioned: library-posters/{id}{ext}. A writer
// replaced the object at this one name.
func LegacyLibraryPosterKey(libraryID int, ext string) string {
	return LibraryPosterPrefix + strconv.Itoa(libraryID) + ext
}

// IsLegacyLibraryPosterKey reports whether key is library libraryID's own
// legacy poster name, with one of the accepted extensions.
func IsLegacyLibraryPosterKey(libraryID int, key string) bool {
	for _, ext := range libraryPosterExtensions {
		if key == LegacyLibraryPosterKey(libraryID, ext) {
			return true
		}
	}
	return false
}

// IsLibraryPosterKey reports whether key has exactly the shape LibraryPosterKey
// builds: a canonical decimal library id, the poster directory, the original
// variant, a 64-character lowercase hex sum, and one of the three extensions.
func IsLibraryPosterKey(key string) bool {
	rest, ok := strings.CutPrefix(key, LibraryPosterPrefix)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !canonicalNumber(parts[0], false) || parts[1] != ImagePoster {
		return false
	}
	sum, ok := strings.CutPrefix(parts[2], OriginalVariant+".")
	if !ok {
		return false
	}
	for _, ext := range libraryPosterExtensions {
		if digest, ok := strings.CutSuffix(sum, ext); ok {
			return lowerHexDigest(digest)
		}
	}
	return false
}

// The two variants of an uploaded profile avatar: the re-encoded original and
// the 256 px display image.
const (
	avatarOriginalVariant = OriginalVariant
	avatarDisplayVariant  = "w256"
)

// AvatarKey returns the key of one variant of an uploaded profile avatar:
// profile-avatars/{user}/{profile}/{revision}/{variant}.webp. The revision is
// the 64-character lowercase hex hash of the encoded variants, and variant is
// "original" or "w256".
func AvatarKey(userID int, profileID, revision, variant string) string {
	return AvatarPrefix + strconv.Itoa(userID) + "/" + profileID + "/" + revision + "/" + variant + ".webp"
}

// AvatarKeyParts is a parsed avatar image key.
type AvatarKeyParts struct {
	UserID    int
	ProfileID string
	// Revision is empty for a legacy flat key.
	Revision string
	// Variant is "original" or "w256".
	Variant string
}

// ParseAvatarKey reads an avatar image key in either shape:
// profile-avatars/{user}/{profile}/{revision}/{variant}.webp (versioned) and
// profile-avatars/{user}/{profile}/{variant}.webp (legacy, empty revision).
// The user is a canonical decimal that fits an int, the profile is a non-empty
// name that is neither "." nor ".." and has no leading or trailing space, the
// revision is a 64-character lowercase hex digest, and the variant is
// "original" or "w256". Any other key under profile-avatars/ is not an avatar
// image: a dotted name, a short digest, another width, an extra directory, a
// retention marker.
func ParseAvatarKey(key string) (AvatarKeyParts, bool) {
	rest, ok := strings.CutPrefix(key, AvatarPrefix)
	if !ok {
		return AvatarKeyParts{}, false
	}
	segments := strings.Split(rest, "/")
	if len(segments) != 3 && len(segments) != 4 {
		return AvatarKeyParts{}, false
	}
	userID, err := strconv.Atoi(segments[0])
	if err != nil || userID <= 0 || strconv.Itoa(userID) != segments[0] {
		return AvatarKeyParts{}, false
	}
	profileID := segments[1]
	if profileID == "" || profileID == "." || profileID == ".." || strings.TrimSpace(profileID) != profileID {
		return AvatarKeyParts{}, false
	}
	parts := AvatarKeyParts{UserID: userID, ProfileID: profileID}
	if len(segments) == 4 {
		if !lowerHexDigest(segments[2]) {
			return AvatarKeyParts{}, false
		}
		parts.Revision = segments[2]
	}
	variant, ok := strings.CutSuffix(segments[len(segments)-1], ".webp")
	if !ok || (variant != avatarOriginalVariant && variant != avatarDisplayVariant) {
		return AvatarKeyParts{}, false
	}
	parts.Variant = variant
	return parts, true
}

// isVersionedAvatarKey reports whether key is an avatar image key whose
// directory names the hash of its bytes.
func isVersionedAvatarKey(key string) bool {
	parts, ok := ParseAvatarKey(key)
	return ok && parts.Revision != ""
}

// collageDirectory is the image-type directory of a collection's generated
// collages (collectionCollageDir in the collection handlers).
const collageDirectory = "collage"

// collageKeyHex is the length of the hex key a collage carries as its
// revision (catalog.CollectionCollageKey).
const collageKeyHex = 16

// CollectionRenditions returns the variant names of the renditions stored
// beside a recognized collection original, narrowest last, or nil for any other
// key. A recognized original is an admin or personal poster upload, an admin
// backdrop upload (original.{64 hex}.webp), or a collage original under either
// prefix (original.{16 hex}.webp). A rendition key is Variant(key, name).
func CollectionRenditions(key string) []string {
	for _, prefix := range []string{CollectionImagePrefix, UserCollectionImagePrefix} {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		parts := strings.Split(rest, "/")
		if len(parts) != 3 || parts[0] == "" {
			return nil
		}
		original := []string{OriginalVariant}
		switch {
		case parts[1] == ImagePoster && isContentAddressedName(parts[2], original):
			return slices.Clone(collectionPosterVariants[1:])
		case parts[1] == ImageBackdrop && prefix == CollectionImagePrefix && isContentAddressedName(parts[2], original):
			return slices.Clone(collectionBackdropVariants[1:])
		case parts[1] == collageDirectory && isCollageOriginalName(parts[2]):
			return slices.Clone(collectionPosterVariants[1:])
		}
		return nil
	}
	return nil
}

// isCollageOriginalName reports whether name is original.{16 hex}.webp.
func isCollageOriginalName(name string) bool {
	stem, ok := strings.CutSuffix(name, ".webp")
	if !ok {
		return false
	}
	variant, revision, ok := strings.Cut(stem, ".")
	return ok && variant == OriginalVariant && lowerHex(revision, collageKeyHex)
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
	return lowerHex(value, sha256Hex)
}

// lowerHex reports whether value is exactly n lowercase hex characters.
func lowerHex(value string, n int) bool {
	if len(value) != n {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
