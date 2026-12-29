// internal/subtitles/types.go
package subtitles

import "time"

// SubtitleFormat represents a subtitle file format.
type SubtitleFormat string

const (
	FormatSRT SubtitleFormat = "srt"
	FormatASS SubtitleFormat = "ass"
	FormatSSA SubtitleFormat = "ssa"
	FormatVTT SubtitleFormat = "vtt"
	FormatSUB SubtitleFormat = "sub"
)

// The provider names Silo gives the subtitles its AI makes, in place of the
// name of a subtitle provider.
const (
	ProviderTranscribed = "transcribed"
	ProviderTranslated  = "translated"
)

// IsAIProvider reports whether provider names a subtitle made by Silo's AI
// (transcribed from audio or translated from another subtitle) rather than
// one a subtitle provider supplied.
func IsAIProvider(provider string) bool {
	return provider == ProviderTranscribed || provider == ProviderTranslated
}

// SearchRequest contains the parameters for searching subtitle providers.
type SearchRequest struct {
	IMDbID    string
	TMDbID    string
	Title     string
	Year      int
	Season    int // 0 for movies
	Episode   int // 0 for movies
	Languages []string
	Filename  string // media filename for provider-side matching
	FileHash  string // OSHash for OpenSubtitles moviehash search
	MediaInfo *MediaMatchInfo
}

// DownloadTarget is the episode a subtitle download is for, so a season-pack
// archive yields that episode's entry. Episode 0 means a movie or a file not
// linked to an episode. EndEpisode is the last episode a multi-episode file
// covers; 0 means the file covers Episode alone.
type DownloadTarget struct {
	Season     int
	Episode    int
	EndEpisode int
}

// MediaMatchInfo holds metadata about the media file for scoring subtitle matches.
type MediaMatchInfo struct {
	ReleaseGroup string
	Resolution   string
	VideoCodec   string
	AudioCodec   string
	Source       string // BluRay, WEB-DL, etc.
}

// SubtitleResult represents a single subtitle search result from a provider.
type SubtitleResult struct {
	ID              string         `json:"id"`
	Provider        string         `json:"provider"`
	Language        string         `json:"language"`
	ReleaseName     string         `json:"release_name"`
	Format          SubtitleFormat `json:"format"`
	Score           float64        `json:"score"`
	Downloads       int            `json:"downloads"`
	HearingImpaired bool           `json:"hearing_impaired"`
	UploadDate      time.Time      `json:"upload_date,omitempty"`
}

// DownloadedSubtitle represents a subtitle that has been downloaded and stored.
type DownloadedSubtitle struct {
	ID              int            `json:"id"`
	MediaFileID     int            `json:"media_file_id"`
	Provider        string         `json:"provider"`
	Language        string         `json:"language"`
	Format          SubtitleFormat `json:"format"`
	ReleaseName     string         `json:"release_name"`
	ContentSHA256   string         `json:"-"`
	Revision        int64          `json:"-"`
	S3Key           string         `json:"-"` // internal, not exposed to frontend
	Score           float64        `json:"score"`
	HearingImpaired bool           `json:"hearing_impaired"`
	DownloadedBy    *int           `json:"-"` // audit only
	CreatedAt       time.Time      `json:"created_at"`
	// Timing is the stored correction applied when the subtitle is delivered
	// to clients. It stays out of the frozen v1 JSON.
	Timing Timing `json:"-"`
}

// ProviderConfig stores the configuration for a subtitle provider.
type ProviderConfig struct {
	ProviderName   string    `json:"provider_name"`
	Enabled        bool      `json:"enabled"`
	APIKey         string    `json:"-"` // never serialized
	HasAPIKey      bool      `json:"has_api_key"`
	Username       string    `json:"-"`
	Password       string    `json:"-"`
	HasCredentials bool      `json:"has_credentials"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SearchResponse contains merged search results and any warnings.
type SearchResponse struct {
	Results  []SubtitleResult `json:"results"`
	Warnings []string         `json:"warnings,omitempty"`
}
