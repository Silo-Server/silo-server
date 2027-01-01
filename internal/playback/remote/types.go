// Package remote coordinates Silo players signed into the same profile.
// An output owns its own playback attempt. A controller uses no stream.
package remote

import "errors"

var (
	ErrInvalid   = errors.New("invalid remote request")
	ErrConflict  = errors.New("remote state changed")
	ErrForbidden = errors.New("remote session is not available to this viewer")
	ErrNotFound  = errors.New("remote target is unavailable")
)

// Actor is derived from an authenticated request, never from a device advertisement.
type Actor struct {
	UserID    int
	ProfileID string
	LoginID   string
}

type SyncRequest = RemoteSyncRequest
type OperationRequest = RemoteOperationRequest
type ResponseRequest = RemoteResponseRequest
type Snapshot = RemoteSnapshot

type RemoteSyncRequest struct {
	Name            string  `json:"name" minLength:"1" maxLength:"120"`
	Platform        string  `json:"platform" enum:"ios,android,tvos,android_tv,roku"`
	SessionID       string  `json:"session_id,omitempty" maxLength:"36"`
	ContentID       string  `json:"content_id,omitempty" maxLength:"512"`
	Position        float64 `json:"position,omitempty" minimum:"0"`
	Paused          bool    `json:"paused,omitempty"`
	AudioTrackID    string  `json:"audio_track_id,omitempty" maxLength:"256"`
	SubtitleTrackID string  `json:"subtitle_track_id,omitempty" maxLength:"256"`
	SubtitlesOff    bool    `json:"subtitles_off,omitempty"`
	// SampledAtMS is when Position was read, on the server's clock.
	SampledAtMS int64 `json:"sampled_at_ms,omitempty" minimum:"0" doc:"When position was read, in server time estimated from server_ms. Requires remote_sample_time_v1."`
	Revision    int64 `json:"revision,omitempty" minimum:"0"`
	WaitMS      int   `json:"wait_ms,omitempty" minimum:"0" maximum:"15000"`
	// Features the device supports. direct_start lets an added TV start
	// without an offer first. channels lets it play TV channels.
	Features  []string `json:"features,omitempty" maxItems:"16" nullable:"false"`
	ChannelID string   `json:"channel_id,omitempty" maxLength:"64" doc:"The TV channel this device plays. session_id is then the viewing ID, and content_id, position, sampled_at_ms and the tracks are left out. Requires remote_channels_v1."`
	// Channel is what the profile sees under ChannelID.
	Channel *Channel `json:"-"`
}

type RemoteOperationRequest struct {
	ID        string   `json:"id" format:"uuid"`
	Action    string   `json:"action" enum:"launch,move,add,remove,only,stop_all,play,pause,seek,tune,save_group,delete_group"`
	SourceID  string   `json:"source_id,omitempty" maxLength:"36"`
	SessionID string   `json:"session_id,omitempty" maxLength:"36"`
	TargetIDs []string `json:"target_ids,omitempty" maxItems:"16" nullable:"false"`
	Position  *float64 `json:"position,omitempty" minimum:"0" nullable:"false"`
	Name      string   `json:"name,omitempty" maxLength:"80"`
	GroupID   string   `json:"group_id,omitempty" maxLength:"36"`
	// What a launch plays. A channel excludes all the others. A tune changes to it.
	ChannelID       string `json:"channel_id,omitempty" maxLength:"64" doc:"The TV channel a launch plays, instead of content_id and file_id, or the one a tune changes to. Requires remote_channels_v1."`
	ContentID       string `json:"content_id,omitempty" maxLength:"512"`
	FileID          string `json:"file_id,omitempty" maxLength:"20"`
	AudioTrackID    string `json:"audio_track_id,omitempty" maxLength:"256"`
	SubtitleTrackID string `json:"subtitle_track_id,omitempty" maxLength:"256"`
	SubtitlesOff    bool   `json:"subtitles_off,omitempty"`
	// Channel is what the profile sees under ChannelID.
	Channel *Channel `json:"-"`
}

type RemoteResponseRequest struct {
	CommandID string   `json:"command_id" format:"uuid"`
	Result    string   `json:"result" enum:"ready,declined,failed,ended,started,applied"`
	Position  *float64 `json:"position,omitempty" minimum:"0" nullable:"false"`
	SessionID string   `json:"session_id,omitempty" maxLength:"36"`
	// SampledAtMS is when Position was read, on the server's clock.
	SampledAtMS int64  `json:"sampled_at_ms,omitempty" minimum:"0" doc:"When position was read, in server time estimated from server_ms. Requires remote_sample_time_v1."`
	Reason      string `json:"reason,omitempty" enum:"stream_limit_reached,channel_unavailable" doc:"Why a start failed. The operation reports it. Only with failed. Requires remote_channels_v1."`
}

type RemoteSnapshot struct {
	SelfID     string            `json:"self_id"`
	Revision   int64             `json:"revision"`
	ServerMS   int64             `json:"server_ms"`
	Devices    []RemoteDevice    `json:"devices" nullable:"false"`
	Groups     []RemoteGroup     `json:"groups" nullable:"false"`
	Commands   []RemoteCommand   `json:"commands" nullable:"false"`
	Operations []RemoteOperation `json:"operations" nullable:"false"`
}

type RemoteDevice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	GroupID  string `json:"group_id,omitempty"`
	Leader   bool   `json:"leader"`
	// Channels is set for a device that can play TV channels.
	Channels      bool   `json:"channels,omitempty"`
	ChannelName   string `json:"channel_name,omitempty"`
	ChannelNumber string `json:"channel_number,omitempty"`
	RemotePlayback
}

type RemotePlayback struct {
	// SessionID is the viewing ID while a channel plays.
	SessionID       string  `json:"session_id,omitempty"`
	ChannelID       string  `json:"channel_id,omitempty"`
	ContentID       string  `json:"content_id,omitempty"`
	FileID          string  `json:"file_id,omitempty"`
	Position        float64 `json:"position"`
	Paused          bool    `json:"paused"`
	AudioTrackID    string  `json:"audio_track_id,omitempty"`
	SubtitleTrackID string  `json:"subtitle_track_id,omitempty"`
	SubtitlesOff    bool    `json:"subtitles_off,omitempty"`
}

type RemoteGroup struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	DeviceIDs []string `json:"device_ids" nullable:"false"`
}

type RemoteCommand struct {
	OperationAction string `json:"operation_action"`
	ID              string `json:"id"`
	OperationID     string `json:"operation_id"`
	Action          string `json:"action"`
	SourceName      string `json:"source_name,omitempty"`
	// RequestedBy is the device whose viewer asked for it, so that a phone can
	// remember its answer. It lasts as long as the sign-in on that device and is
	// not its ID in the roster. Missing when nobody asked, as between two episodes.
	RequestedBy       string `json:"requested_by,omitempty"`
	RequestedByName   string `json:"requested_by_name,omitempty"`
	ExecuteAtMS       int64  `json:"execute_at_ms,omitempty"`
	ExpiresAtMS       int64  `json:"expires_at_ms"`
	PlaybackAttemptID string `json:"playback_attempt_id,omitempty"`
	RemotePlayback
}

type RemoteOperation struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Skipped names the requested screens that did not start.
	Skipped []string `json:"skipped,omitempty" nullable:"false"`
}
