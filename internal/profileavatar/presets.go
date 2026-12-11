package profileavatar

import (
	"hash/crc32"
	"regexp"
	"slices"
	"strings"
)

const PresetPrefix = "preset:"

// Keep this list and its order fixed. A profile with a retired preset must
// keep its animal across restarts, replicas, renames and catalog additions.
var replacements = [...]string{
	"farm-cow", "farm-hen", "farm-pig", "farm-sheep", "farm-horse", "farm-sheepdog",
	"farm-cat", "farm-duck", "farm-goat", "farm-donkey", "farm-rabbit", "farm-alpaca",
}

var retiredPreset = regexp.MustCompile(`^(avatar-[1-8]|dicebear:[[:space:]]*(identicon|initials|bottts-neutral|fun-emoji|pixel-art-neutral)[[:space:]]*:[[:space:]]*[a-zA-Z0-9-]{1,64})$`)

// Reference maps stored references and writes from older clients to the
// same preset without rewriting profiles on read. Uploads and empty values
// retain their original meaning. Unknown IDs never become paths.
func Reference(profileID, ref string) string {
	id := strings.TrimPrefix(strings.TrimSpace(ref), PresetPrefix)
	if retiredPreset.MatchString(id) {
		id = replacements[crc32.ChecksumIEEE([]byte(profileID))%uint32(len(replacements))]
	}
	if knownPreset(id) {
		return PresetPrefix + id
	}
	return ref
}

func knownPreset(id string) bool {
	switch id {
	case "farm-bea", "farm-otis", "farm-june", "farm-kit", "farm-dev", "farm-rosa", "farm-max", "farm-malik",
		"farm-hana", "farm-samir", "farm-lou", "farm-amina", "farm-tala", "farm-luis", "farm-mei", "farm-arun",
		"farm-corn", "farm-pumpkin", "farm-apple", "farm-carrot",
		"farm-barn", "farm-silo", "farm-windmill", "farm-farmhouse",
		"farm-tractor", "farm-harvester", "farm-pickup", "farm-loader":
		return true
	}
	return slices.Contains(replacements[:], id)
}

// PresetURL only serves bundled, allowlisted images.
func PresetURL(ref string) string {
	id := strings.TrimPrefix(ref, PresetPrefix)
	if !knownPreset(id) {
		return ""
	}
	return "/profile-avatars/" + id + ".png"
}
