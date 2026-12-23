package playback

import "strings"

// The causes a play's end can record next to its end reason. An end without
// one records none: an ordinary client stop, an idle expiry, and any end the
// server cannot attribute.
const (
	// EndCauseAdminStop: an administrator stopped or terminated the play.
	EndCauseAdminStop = "admin_stop"
	// EndCauseAdminCommandUnconfirmed: the player did not confirm an
	// administrator's pause or resume, so the server ended the play.
	EndCauseAdminCommandUnconfirmed = "admin_command_unconfirmed"
	// EndCausePausedTimeout: the play stayed paused past the administrator's
	// timeout.
	EndCausePausedTimeout = "paused_timeout"
	// EndCauseNoProgress: the play made no playback progress for
	// NoProgressSessionGrace.
	EndCauseNoProgress = "no_progress"
)

// EndCauses lists every cause in its published order.
var EndCauses = []string{EndCauseAdminStop, EndCauseAdminCommandUnconfirmed, EndCausePausedTimeout, EndCauseNoProgress}

// maxStopNoteRunes is the longest reason the API accepts.
const maxStopNoteRunes = 1024

// StopMetadata is what an end records beyond its reason: its cause and the
// administrator's note. The zero value records neither. Both belong to the
// end that won, so they are always stored and replaced together.
type StopMetadata struct {
	Cause string `json:"cause,omitempty"`
	Note  string `json:"note,omitempty"`
}

// AdminStopMetadata is the metadata of an end an administrator caused. The
// note is cleaned here, once: PostgreSQL refuses NUL and invalid UTF-8, and a
// strange reason must never make a stop fail.
func AdminStopMetadata(cause, reason string) StopMetadata {
	note := strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(reason, ""), "\x00", ""))
	if runes := []rune(note); len(runes) > maxStopNoteRunes {
		note = strings.TrimSpace(string(runes[:maxStopNoteRunes]))
	}
	return StopMetadata{Cause: cause, Note: note}
}
