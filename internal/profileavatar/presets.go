package profileavatar

import (
	"hash/crc32"
	"regexp"
	"strings"
)

const PresetPrefix = "preset:"

// Keep this list and its order fixed. A profile with a retired preset must
// keep its animal across restarts, replicas, renames and catalog additions.
var replacements = [...]string{
	"farm-cow", "farm-hen", "farm-pig", "farm-sheep", "farm-horse", "farm-sheepdog",
	"farm-cat", "farm-duck", "farm-goat", "farm-donkey", "farm-rabbit", "farm-alpaca",
}

var legacySeed = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func retiredPreset(id string) bool {
	switch id {
	case "avatar-1", "avatar-2", "avatar-3", "avatar-4", "avatar-5", "avatar-6", "avatar-7", "avatar-8":
		return true
	}
	value, ok := strings.CutPrefix(id, "dicebear:")
	if !ok {
		return false
	}
	// The old API trimmed Unicode whitespace for validation but stored the original fields.
	style, seed, _ := strings.Cut(value, ":")
	switch strings.TrimSpace(style) {
	case "identicon", "initials", "bottts-neutral", "fun-emoji", "pixel-art-neutral":
		return legacySeed.MatchString(strings.TrimSpace(seed))
	}
	return false
}

// Reference maps stored references and writes from older clients to the
// same preset without rewriting profiles on read. Uploads and empty values
// retain their original meaning. Unknown IDs never become paths.
func Reference(profileID, ref string) string {
	id := strings.TrimPrefix(strings.TrimSpace(ref), PresetPrefix)
	if retiredPreset(id) {
		id = replacements[crc32.ChecksumIEEE([]byte(profileID))%uint32(len(replacements))]
	}
	if knownPreset(id) {
		return PresetPrefix + id
	}
	return ref
}

func knownPreset(id string) bool {
	_, ok := presetIDs[id]
	return ok
}

// PresetURL is the public static path of a bundled, allowlisted image. Released
// apps still build it; new links come from PresetImages.
func PresetURL(ref string) string {
	id := strings.TrimPrefix(ref, PresetPrefix)
	if !knownPreset(id) {
		return ""
	}
	return "/profile-avatars/" + id + ".png"
}
