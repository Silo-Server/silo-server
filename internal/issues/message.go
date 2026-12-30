package issues

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// categoryLabels name categories in the plain English the tracker message
// uses. It is data sent to another service, not interface text.
var categoryLabels = map[string]string{
	CategoryVideo:     "Video issue",
	CategoryAudio:     "Audio issue",
	CategorySubtitles: "Subtitle issue",
	CategoryMetadata:  "Wrong details or artwork",
	CategoryVersion:   "Wrong version or edition",
	CategoryOther:     "Issue",
}

// composeTrackerMessage is the plain text the host sends a tracker with a new
// issue: the reporter's words, what and where, the version, a short technical
// line, who reported it, and the marker line plugins find the issue by.
func composeTrackerMessage(it Issue, reporter, description string, positionMS *int64, pc *PlaybackContext) string {
	var b strings.Builder
	if d := strings.TrimSpace(markerLike.ReplaceAllString(description, "")); d != "" {
		b.WriteString(d)
		b.WriteString("\n\n")
	}
	label := categoryLabels[it.Category]
	if label == "" {
		label = categoryLabels[CategoryOther]
	}
	fmt.Fprintf(&b, "%s: %s\n", label, trackerSubject(it))
	if it.Version != nil {
		if v := it.Version.Label(); v != "" {
			fmt.Fprintf(&b, "Version: %s\n", v)
		}
	}
	if positionMS != nil {
		fmt.Fprintf(&b, "At: %s\n", formatPosition(*positionMS))
	}
	if pc != nil {
		if line := playbackLine(pc); line != "" {
			fmt.Fprintf(&b, "Playback: %s\n", line)
		}
	}
	if reporter = strings.TrimSpace(reporter); reporter != "" {
		fmt.Fprintf(&b, "Reported by %s via Silo.\n", reporter)
	} else {
		b.WriteString("Reported via Silo.\n")
	}
	fmt.Fprintf(&b, "Silo issue %s", it.ID)
	return b.String()
}

// markerLike matches a line of reporter text that reads like the marker line,
// which is dropped so the last line is the only one a plugin can find.
var markerLike = regexp.MustCompile(`(?im)^[ \t]*silo issue\b.*$`)

// trackerSubject names the target, such as `Severance S01E03 "Half Loop"`.
func trackerSubject(it Issue) string {
	title := it.Title
	if it.Year != nil && *it.Year > 0 {
		title = fmt.Sprintf("%s (%d)", title, *it.Year)
	}
	switch it.Kind {
	case KindSeason:
		if it.SeasonNumber != nil {
			return fmt.Sprintf("%s season %d", title, *it.SeasonNumber)
		}
	case KindEpisode:
		if it.SeasonNumber != nil && it.EpisodeNumber != nil {
			s := fmt.Sprintf("%s S%02dE%02d", title, *it.SeasonNumber, *it.EpisodeNumber)
			if it.EpisodeTitle != "" {
				s += fmt.Sprintf(" %q", it.EpisodeTitle)
			}
			if it.Numbering != "" {
				s += " (" + strings.ToUpper(it.Numbering) + " numbering)"
			}
			return s
		}
	}
	return title
}

func formatPosition(ms int64) string {
	total := ms / 1000
	h, m, s := total/3600, (total%3600)/60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func playbackLine(pc *PlaybackContext) string {
	var parts []string
	if pc.PlayMethod != "" {
		method := pc.PlayMethod
		if len(pc.AdaptationReasons) > 0 {
			method += " (" + strings.Join(pc.AdaptationReasons, ", ") + ")"
		}
		parts = append(parts, method)
	}
	if pc.ClientName != "" {
		client := pc.ClientName
		if pc.ClientVersion != "" {
			client += " " + pc.ClientVersion
			if pc.ClientBuild != "" {
				client += " (" + pc.ClientBuild + ")"
			}
		}
		parts = append(parts, "on "+client)
	}
	if pc.TargetResolution != "" || pc.TargetVideoCodec != "" {
		parts = append(parts, strings.TrimSpace("to "+pc.TargetResolution+" "+pc.TargetVideoCodec))
	}
	if sub := pc.Subtitle; sub != nil {
		parts = append(parts, strings.Join(strings.Fields("subtitles "+sub.Language+" "+sub.Codec+" ("+sub.Delivery+")"), " "))
	}
	return strings.Join(parts, ", ")
}

// decodeIssueJSON fills an issue's JSON columns.
func decodeIssueJSON(it *Issue, providers, episodeProviders, version []byte) {
	_ = json.Unmarshal(providers, &it.ProviderIDs)
	_ = json.Unmarshal(episodeProviders, &it.EpisodeProviderIDs)
	if len(version) > 0 {
		var v VersionSnapshot
		if json.Unmarshal(version, &v) == nil {
			it.Version = &v
		}
	}
}
