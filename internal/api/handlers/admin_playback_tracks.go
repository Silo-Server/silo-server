package handlers

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// ErrAdminPlaybackTracksFileNotFound reports that no media file has the
// requested id.
var ErrAdminPlaybackTracksFileNotFound = errors.New("media file not found")

// AdminPlaybackAudioTrack is one audio stream at the ordinal set_audio_track
// addresses: its position among the file's audio streams.
type AdminPlaybackAudioTrack struct {
	Index    int    `json:"index" doc:"Audio-stream ordinal, the value set_audio_track sends as audio_track_index"`
	TrackID  string `json:"track_id" doc:"V3 track identity, file:{media_file_id}:audio:{index}"`
	Language string `json:"language,omitempty" doc:"Track language: BCP 47 tag, empty when unknown"`
	Title    string `json:"title,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Channels int    `json:"channels,omitempty"`
	Default  bool   `json:"default"`
}

// AdminPlaybackSubtitleTrack is one subtitle track at its V3 combined
// ordinal, the value set_subtitle_track addresses.
type AdminPlaybackSubtitleTrack struct {
	Index           int    `json:"index" doc:"V3 combined subtitle ordinal (external, then embedded, then downloaded tracks), the value set_subtitle_track sends as subtitle_track_index"`
	TrackID         string `json:"track_id" doc:"V3 track identity, file:{media_file_id}:subtitle:{index}"`
	Source          string `json:"source" enum:"external,embedded,downloaded" doc:"Where the track comes from"`
	Language        string `json:"language,omitempty" doc:"Subtitle language: BCP 47 tag, empty when unknown"`
	Label           string `json:"label,omitempty"`
	Codec           string `json:"codec,omitempty"`
	Forced          bool   `json:"forced"`
	HearingImpaired bool   `json:"hearing_impaired"`
	Unplayable      bool   `json:"unplayable,omitempty" doc:"No route can show this track; a player refuses it"`
}

// AdminPlaybackTracksView lists a media file's tracks at the indexes the
// administrator track commands use.
type AdminPlaybackTracksView struct {
	FileID    int                          `json:"file_id"`
	Audio     []AdminPlaybackAudioTrack    `json:"audio"`
	Subtitles []AdminPlaybackSubtitleTrack `json:"subtitles"`
}

// PlaybackTracks lists fileID's audio streams and its combined subtitle
// inventory, built by the same rule a playback plan publishes, so an
// administrator picks the index the player resolves. The file's tracks come
// from the database, so this answers on any replica.
func (h *AdminPlaybackControlHandler) PlaybackTracks(ctx context.Context, fileID int) (AdminPlaybackTracksView, error) {
	if h == nil || h.playback == nil || h.playback.fileResolver == nil {
		return AdminPlaybackTracksView{}, ErrAdminPlaybackCommandUnavailable
	}
	file, err := h.playback.fileResolver.GetByID(ctx, fileID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && file == nil) {
		return AdminPlaybackTracksView{}, ErrAdminPlaybackTracksFileNotFound
	}
	if err != nil {
		return AdminPlaybackTracksView{}, err
	}
	additional, err := h.playback.listDownloadedSubtitlesV3(ctx, file)
	if err != nil {
		return AdminPlaybackTracksView{}, err
	}
	return adminPlaybackTracks(file, additional), nil
}

func adminPlaybackTracks(file *models.MediaFile, additional []playback.SubtitleInventoryEntryV3) AdminPlaybackTracksView {
	view := AdminPlaybackTracksView{
		FileID:    file.ID,
		Audio:     make([]AdminPlaybackAudioTrack, 0, len(file.AudioTracks)),
		Subtitles: []AdminPlaybackSubtitleTrack{},
	}
	for index, track := range file.AudioTracks {
		view.Audio = append(view.Audio, AdminPlaybackAudioTrack{
			Index:    index,
			TrackID:  playback.TrackIDV3(file.ID, "audio", index),
			Language: track.Language,
			Title:    firstNonEmpty(track.Title, track.EmbeddedTitle),
			Codec:    track.Codec,
			Profile:  track.Profile,
			Channels: track.Channels,
			Default:  track.Default,
		})
	}
	for _, item := range playback.BuildSubtitleInventoryV3(file, additional) {
		view.Subtitles = append(view.Subtitles, AdminPlaybackSubtitleTrack{
			Index:           item.CombinedIndex,
			TrackID:         item.TrackID,
			Source:          item.Source,
			Language:        item.Language,
			Label:           item.Label,
			Codec:           item.Codec,
			Forced:          item.Forced,
			HearingImpaired: item.HearingImpaired,
			Unplayable:      item.Unplayable,
		})
	}
	return view
}
