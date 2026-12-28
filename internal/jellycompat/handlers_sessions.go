package jellycompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

const compatSessionTranscode = "Transcode"

// Jellyfin RepeatMode and PlaybackOrder values for a Silo session, which has
// no queue controls.
const (
	compatRepeatNone           = "RepeatNone"
	compatPlaybackOrderDefault = "Default"
)

// sessionPlayStateDTO is Jellyfin's PlayerStateInfo. CanSeek, IsPaused,
// IsMuted, RepeatMode and PlaybackOrder are required by jellyfin-sdk-kotlin,
// which rejects the whole /Sessions list without them.
type sessionPlayStateDTO struct {
	PositionTicks       int64  `json:"PositionTicks"`
	CanSeek             bool   `json:"CanSeek"`
	IsPaused            bool   `json:"IsPaused"`
	IsMuted             bool   `json:"IsMuted"`
	RepeatMode          string `json:"RepeatMode"`
	PlaybackOrder       string `json:"PlaybackOrder"`
	PlayMethod          string `json:"PlayMethod,omitempty"`
	AudioStreamIndex    *int   `json:"AudioStreamIndex,omitempty"`
	SubtitleStreamIndex *int   `json:"SubtitleStreamIndex,omitempty"`
}

type sessionInfoDTO struct {
	ID                    string               `json:"Id"`
	UserID                string               `json:"UserId"`
	UserName              string               `json:"UserName,omitempty"`
	Client                string               `json:"Client,omitempty"`
	DeviceID              string               `json:"DeviceId,omitempty"`
	DeviceName            string               `json:"DeviceName,omitempty"`
	LastActivityDate      string               `json:"LastActivityDate"`
	LastPlaybackCheckIn   string               `json:"LastPlaybackCheckIn"`
	IsActive              bool                 `json:"IsActive"`
	SupportsMediaControl  bool                 `json:"SupportsMediaControl"`
	SupportsRemoteControl bool                 `json:"SupportsRemoteControl"`
	HasCustomDeviceName   bool                 `json:"HasCustomDeviceName"`
	PlayableMediaTypes    []string             `json:"PlayableMediaTypes"`
	SupportedCommands     []string             `json:"SupportedCommands"`
	PlayState             *sessionPlayStateDTO `json:"PlayState,omitempty"`
	NowPlayingItem        *baseItemDTO         `json:"NowPlayingItem,omitempty"`
}

// compatSessionInfoID names a play in the session list with 32 lowercase hex
// characters, the shape of a Jellyfin SessionInfo.Id. It is derived from the
// play session ID rather than being it: that ID alone authorizes the play's
// media requests, and a session list is copied into logs and diagnostics that
// do not treat an "Id" as a secret. It stays the same for the life of the
// play and begins with the fingerprint that log lines record for it.
func compatSessionInfoID(playSessionID string) string {
	sum := sha256.Sum256([]byte(playSessionID))
	return hex.EncodeToString(sum[:16])
}

// HandleSessions lists playback sessions owned by this exact login/API token.
// Remote control is unavailable, so controllable-session queries return empty.
func (h *PlaybackHandler) HandleSessions(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	q := newCaseInsensitiveQuery(r.URL.Query())
	result := make([]sessionInfoDTO, 0)
	if q.Get("controllableByUserId") != "" {
		writeJSON(w, 200, result)
		return
	}
	activeWithin := int64(0)
	filterActivity := false
	if raw := q.Get("activeWithinSeconds"); raw != "" {
		var err error
		filterActivity = true
		activeWithin, err = strconv.ParseInt(raw, 10, 32)
		if err != nil || activeWithin < 0 {
			writeError(w, 400, "BadRequest", "Invalid activeWithinSeconds")
			return
		}
	}
	lister, ok := h.playbackStore.(activePlayLister)
	if !ok {
		writeCompatUpstreamError(w, fmt.Errorf("session listing unavailable"))
		return
	}
	sessions, err := lister.ListActiveForToken(r.Context(), session.Token)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, play := range sessions {
		if play.UpstreamSessionID == "" || q.Get("deviceId") != "" && q.Get("deviceId") != play.ClientDeviceID {
			continue
		}
		dto := sessionInfoDTO{ID: compatSessionInfoID(play.ID), UserID: compatUserID(session.PseudoUserID), UserName: session.Username, DeviceID: play.ClientDeviceID, LastActivityDate: play.UpdatedAt.UTC().Format(time.RFC3339Nano), IsActive: true, PlayableMediaTypes: []string{}, SupportedCommands: []string{}}
		activity := play.UpdatedAt
		playingFileID := play.UpstreamMediaFileID
		if h.sessionMgr != nil {
			if native, err := h.sessionMgr.GetSession(play.UpstreamSessionID); err == nil && native != nil && native.UserID == session.StreamAppUserID && native.ProfileID == session.ProfileID {
				dto.Client = native.ClientName
				playingFileID = cmp.Or(native.MediaFileID, playingFileID)
				activity = native.LastActivityAt
				if activity.IsZero() {
					activity = native.UpdatedAt
				}
				dto.LastActivityDate = activity.UTC().Format(time.RFC3339Nano)
				method := ""
				switch native.PlayMethod {
				case playback.PlayDirect:
					method = "DirectPlay"
				case playback.PlayRemux:
					method = "DirectStream"
					// An HLS copy is admitted as a remux, but the client plays
					// its TranscodingUrl, which Jellyfin reports as Transcode.
					if play.UpstreamPlayMethod == string(playback.PlayTranscode) {
						method = compatSessionTranscode
					}
				case playback.PlayTranscode:
					method = compatSessionTranscode
				}
				dto.PlayState = &sessionPlayStateDTO{PositionTicks: secondsToTicks(native.Position), CanSeek: true, IsPaused: native.IsPaused, RepeatMode: compatRepeatNone, PlaybackOrder: compatPlaybackOrderDefault, PlayMethod: method}
				for _, source := range play.MediaSources {
					if source.FileID == native.MediaFileID {
						dto.PlayState.AudioStreamIndex = source.SelectedAudioStreamIndex
						dto.PlayState.SubtitleStreamIndex = source.SelectedSubtitleStreamIndex
						break
					}
				}
			}
		}
		dto.LastPlaybackCheckIn = dto.LastActivityDate
		if filterActivity && time.Since(activity) > time.Duration(activeWithin)*time.Second {
			continue
		}
		if h.content != nil {
			detail, err := h.content.GetItemDetail(r.Context(), session, play.ItemID, nil)
			if err == nil && detail != nil {
				m := newMapper(h.codec, h.cfg)
				m.ratings = h.ratings
				playing := playingVersionFirst(*detail, playingFileID)
				item := m.itemFromDetailWithFields(playing, false, nil, nowPlayingFields)
				item.MediaStreams = h.playingSourceStreams(&playing, playingFileID)
				item.CanDownload, item.MediaSourceCount = false, 0
				dto.NowPlayingItem = &item
			}
		}
		result = append(result, dto)
	}
	writeJSON(w, 200, result)
}

// nowPlayingFields are the Fields Jellyfin's SessionManager.GetItemInfo keeps
// on a session's NowPlayingItem: it leaves out People, media sources and
// streams, SortName, CanDownload, MediaSourceCount, and the per-library
// counts and settings, then fills MediaStreams from the playing source alone
// (playingSourceStreams).
var nowPlayingFields = parseRequestedFields("Chapters,DateCreated,ExternalUrls,Genres,OriginalTitle,Overview,Path,ProviderIds,Studios,Taglines,Trickplay")

// playingVersionFirst returns detail with the version a session plays moved
// to the front, so the fields the mapper reads from the first version (path,
// runtime, container, dimensions) describe what is playing. Jellyfin models
// each version as its own item, so its NowPlayingItem is that version.
func playingVersionFirst(detail upstreamItemDetail, fileID int) upstreamItemDetail {
	for i, version := range detail.Versions {
		if version.FileID != fileID || i == 0 {
			continue
		}
		// A fresh slice: the detail's own Versions must not be reordered in place.
		versions := append(detail.Versions[:0:0], version)
		versions = append(versions, detail.Versions[:i]...)
		versions = append(versions, detail.Versions[i+1:]...)
		detail.Versions = versions
		break
	}
	return detail
}

// playingSourceStreams are the media streams of the version a session plays,
// or none when the item has no such version.
func (h *PlaybackHandler) playingSourceStreams(detail *upstreamItemDetail, fileID int) []mediaStreamDTO {
	for _, version := range detail.Versions {
		if version.FileID == fileID {
			return buildMediaStreams(h.codec.EncodeStringID(EncodedIDItem, detail.ContentID), h.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID)), version)
		}
	}
	return nil
}

// HandleSessionPlayingPing refreshes activity without reporting a zero position.
func (h *PlaybackHandler) HandleSessionPlayingPing(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	id := newCaseInsensitiveQuery(r.URL.Query()).Get("playSessionId")
	if id == "" {
		writeError(w, 400, "BadRequest", "playSessionId is required")
		return
	}
	play, ok := h.playbackStore.Get(id)
	if !ok {
		play, ok = h.playbackStore.FindByClientPlaySessionID(session.Token, id)
	}
	if !ok || play.CompatToken != session.Token {
		writeError(w, 404, "NotFound", "Playback session not found")
		return
	}

	toucher, ok := h.playbackStore.(interface {
		TouchActiveForToken(context.Context, string, string) error
	})
	if !ok {
		writeCompatUpstreamError(w, fmt.Errorf("durable session keepalive unavailable"))
		return
	}
	if err := toucher.TouchActiveForToken(r.Context(), play.ID, session.Token); err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			writeError(w, http.StatusNotFound, "NotFound", "Playback session not found")
			return
		}
		writeCompatUpstreamError(w, err)
		return
	}

	if play.UpstreamSessionID != "" && h.sessionMgr != nil {
		if native, err := h.sessionMgr.GetSession(play.UpstreamSessionID); err == nil && native != nil && native.UserID == session.StreamAppUserID && native.ProfileID == session.ProfileID {
			if toucher, ok := h.sessionMgr.(interface{ TouchActivity(string) error }); ok {
				if err := toucher.TouchActivity(play.UpstreamSessionID); err != nil {
					writeCompatUpstreamError(w, err)
					return
				}
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
