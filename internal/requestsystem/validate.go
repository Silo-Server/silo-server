package requestsystem

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/bookid"
)

// Limits of one call and one record. The contract names the first three; the
// others keep a faulty plugin from filling a row or an index.
const (
	MaxWrites    = 50
	MaxRecordIDs = 100
	MaxDataBytes = 64 << 10

	maxFound        = 100       // in one page
	maxRecordBytes  = 256 << 10 // everything but the private data
	maxExternalIDs  = 16
	maxPermissions  = 32
	maxUniqueKeys   = 100
	maxKeyBytes     = 256
	maxSeasonNumber = 100_000
)

// InvalidWriteError reports a write the plugin should never have sent, as
// opposed to one that lost to another change. Nothing was written.
type InvalidWriteError struct {
	Index  int
	Reason string
}

func (e *InvalidWriteError) Error() string {
	return fmt.Sprintf("request record write %d: %s", e.Index, e.Reason)
}

func validKey(s string) bool {
	return s != "" && len(s) <= maxKeyBytes && s == strings.TrimSpace(s) && !strings.ContainsRune(s, 0)
}

// LooksUp reports whether Silo looks titles of this media type up itself, by
// their TMDB ID. Any other type is the plugin's to find, even one it names by a
// TMDB ID too.
func LooksUp(mediaType string) bool {
	return mediaType == contract.MediaMovie || mediaType == contract.MediaSeries
}

// TitleKeys returns the lookup keys of a title, sorted, one per external ID.
// A title it cannot use has none.
func TitleKeys(title *pluginv1.RequestTitle) []string {
	mediaType := title.GetMediaType()
	if contract.ValidateMediaType(mediaType) != nil {
		return nil
	}
	if len(title.GetExternalIds()) > maxExternalIDs {
		return nil
	}
	keys := make([]string, 0, len(title.GetExternalIds()))
	for provider, id := range title.GetExternalIds() {
		if !validKey(provider) || strings.Contains(provider, ":") || !validKey(id) {
			return nil
		}
		// The same ISBN can be written with ten digits or with hyphens.
		keys = append(keys, mediaType+":"+provider+":"+bookid.CanonicalProviderID(provider, id))
	}
	slices.Sort(keys)
	return keys
}

// SameTitle reports whether two titles are one: they are of one media type,
// share an external ID and disagree on none.
func SameTitle(a, b *pluginv1.RequestTitle) bool { return sameTitle(TitleKeys(a), TitleKeys(b)) }

// sameTitle reports whether two titles' keys name one title: they share an
// external ID and disagree on none.
func sameTitle(a, b []string) bool {
	provider := func(key string) string {
		mediaType, rest, _ := strings.Cut(key, ":")
		name, _, _ := strings.Cut(rest, ":")
		return mediaType + ":" + name
	}
	ids := make(map[string]string, len(a))
	for _, key := range a {
		ids[provider(key)] = key
	}
	shared := false
	for _, key := range b {
		if other, ok := ids[provider(key)]; ok {
			if other != key {
				return false
			}
			shared = true
		}
	}
	return shared
}

// checkFields refuses plugin fields that cannot be stored or are over a
// limit. It returns the reason, or "".
func checkFields(record *pluginv1.RequestRecord) string {
	if _, ok := pluginv1.RequestPhase_name[int32(record.GetPhase())]; !ok || record.GetPhase() == phaseUnset {
		return "phase is required"
	}
	if record.GetFailed() && record.GetPhase() != phaseEnded {
		return "only an ended request can be marked failed"
	}
	if len(record.GetData()) > MaxDataBytes {
		return "data exceeds 64 KiB"
	}
	if proto.Size(record)-len(record.GetData()) > maxRecordBytes {
		return "the record exceeds 256 KiB without its data"
	}
	if len(record.GetPermissions()) > maxPermissions || !allValidKeys(record.GetPermissions()) {
		return fmt.Sprintf("permissions must be at most %d keys of 1 to %d bytes", maxPermissions, maxKeyBytes)
	}
	if len(record.GetUniqueKeys()) > maxUniqueKeys || !allValidKeys(record.GetUniqueKeys()) {
		return fmt.Sprintf("unique_keys must be at most %d keys of 1 to %d bytes", maxUniqueKeys, maxKeyBytes)
	}
	if record.GetDueAt() != nil && record.GetDueAt().CheckValid() != nil {
		return "due_at is not a valid time"
	}
	texts := []string{record.GetLabel(), record.GetDetail(), record.GetReason()}
	for _, part := range record.GetParts() {
		texts = append(texts, part.GetLabel(), part.GetDetail())
	}
	for _, action := range record.GetActions() {
		texts = append(texts, action.GetId(), action.GetLabel(), action.GetPermission(), action.GetStyle(), action.GetConfirmText())
	}
	if slices.ContainsFunc(texts, func(s string) bool { return strings.ContainsRune(s, 0) }) {
		return "text must not contain NUL"
	}
	return ""
}

// checkTitle refuses a new record's title and seasons, or returns "".
func checkTitle(record *pluginv1.RequestRecord) string {
	title := record.GetTitle()
	switch {
	case len(TitleKeys(title)) == 0:
		return "title needs a media type and an external ID"
	case strings.ContainsRune(title.GetName()+title.GetCreator(), 0):
		return "text must not contain NUL"
	case len(record.GetSeasons()) > 0 && title.GetMediaType() != contract.MediaSeries:
		return "only a series has seasons"
	case slices.ContainsFunc(record.GetSeasons(), func(n int32) bool { return n < 0 || n > maxSeasonNumber }):
		return "a season number is out of range"
	}
	return ""
}

func allValidKeys(keys []string) bool {
	return !slices.ContainsFunc(keys, func(key string) bool { return !validKey(key) })
}

// sortedSet returns the distinct values in order, never nil.
func sortedSet[T int32 | string](values []T) []T {
	set := append([]T{}, values...)
	slices.Sort(set)
	return slices.Compact(set)
}
