package jellycompat

import (
	"cmp"
	"encoding/json"
	"strings"
)

// queryResultDTO mirrors Jellyfin's common paged result envelope.
type queryResultDTO struct {
	Items            []baseItemDTO `json:"Items"`
	TotalRecordCount int           `json:"TotalRecordCount"`
	StartIndex       int           `json:"StartIndex"`
}

// themeMediaResultDTO mirrors Jellyfin's ThemeMediaResult. OwnerId is required:
// jellyfin-sdk-kotlin models it as non-nullable, so omitting it fails client
// deserialization even for an empty result.
type themeMediaResultDTO struct {
	Items            []baseItemDTO `json:"Items"`
	TotalRecordCount int           `json:"TotalRecordCount"`
	StartIndex       int           `json:"StartIndex"`
	OwnerID          string        `json:"OwnerId"`
}

// nameGuidPair mirrors Jellyfin's MediaBrowser.Model.Dto.NameGuidPair.
type nameGuidPair struct {
	Name string `json:"Name"`
	ID   string `json:"Id"`
}

// nameValuePair mirrors Jellyfin's MediaBrowser.Model.Dto.NameValuePair.
type nameValuePair struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

// queryFiltersDTO mirrors Jellyfin's MediaBrowser.Model.Querying.QueryFilters,
// the v2 (/Items/Filters2) shape. It differs from the legacy /Items/Filters
// result (QueryFiltersLegacy): Genres are NameGuidPair, and AudioLanguages /
// SubtitleLanguages replace OfficialRatings / Years. Every field defaults to an
// empty (non-nil) slice so the JSON is always arrays, never null.
type queryFiltersDTO struct {
	Genres            []nameGuidPair  `json:"Genres"`
	Tags              []string        `json:"Tags"`
	AudioLanguages    []nameValuePair `json:"AudioLanguages"`
	SubtitleLanguages []nameValuePair `json:"SubtitleLanguages"`
}

type baseItemDTO struct {
	ServerID                 string                                 `json:"ServerId,omitempty"`
	ID                       string                                 `json:"Id"`
	ChannelID                *string                                `json:"ChannelId,omitempty"`
	DateCreated              string                                 `json:"DateCreated,omitempty"`
	Type                     string                                 `json:"Type,omitempty"`
	MediaType                string                                 `json:"MediaType,omitempty"`
	Name                     string                                 `json:"Name"`
	IsFolder                 bool                                   `json:"IsFolder"`
	IsHD                     bool                                   `json:"IsHD,omitempty"`
	CanDelete                bool                                   `json:"CanDelete,omitempty"`
	CanDownload              bool                                   `json:"CanDownload,omitempty"`
	HasSubtitles             bool                                   `json:"HasSubtitles,omitempty"`
	SupportsSync             bool                                   `json:"SupportsSync,omitempty"`
	EnableMediaSourceDisplay bool                                   `json:"EnableMediaSourceDisplay,omitempty"`
	Container                string                                 `json:"Container,omitempty"`
	LocationType             string                                 `json:"LocationType,omitempty"`
	VideoType                string                                 `json:"VideoType,omitempty"`
	PlayAccess               string                                 `json:"PlayAccess,omitempty"`
	Etag                     string                                 `json:"Etag,omitempty"`
	DisplayPreferencesID     string                                 `json:"DisplayPreferencesId,omitempty"`
	CollectionType           string                                 `json:"CollectionType,omitempty"`
	RunTimeTicks             int64                                  `json:"RunTimeTicks,omitempty"`
	ProductionYear           int                                    `json:"ProductionYear,omitempty"`
	OfficialRating           string                                 `json:"OfficialRating,omitempty"`
	CommunityRating          *float64                               `json:"CommunityRating,omitempty"`
	CriticRating             *float64                               `json:"CriticRating,omitempty"`
	Overview                 string                                 `json:"Overview,omitempty"`
	OriginalTitle            string                                 `json:"OriginalTitle,omitempty"`
	OriginalLanguage         string                                 `json:"OriginalLanguage,omitempty"`
	PremiereDate             string                                 `json:"PremiereDate,omitempty"`
	Path                     string                                 `json:"Path,omitempty"`
	ExternalURLs             []map[string]any                       `json:"ExternalUrls,omitzero"`
	RemoteTrailers           []map[string]any                       `json:"RemoteTrailers,omitzero"`
	Genres                   []string                               `json:"Genres,omitzero"`
	GenreItems               []namePairDTO                          `json:"GenreItems,omitzero"`
	Studios                  []namePairDTO                          `json:"Studios,omitzero"`
	Taglines                 []string                               `json:"Taglines,omitzero"`
	Tags                     []string                               `json:"Tags,omitzero"`
	ProviderIDs              map[string]string                      `json:"ProviderIds,omitempty"`
	ProductionLocations      []string                               `json:"ProductionLocations,omitzero"`
	ImageTags                map[string]string                      `json:"ImageTags"`
	PrimaryImageItemID       string                                 `json:"PrimaryImageItemId,omitempty"`
	BackdropImageTags        jsonStringArray                        `json:"BackdropImageTags"`
	PrimaryImageAspectRatio  *float64                               `json:"PrimaryImageAspectRatio,omitempty"`
	ImageBlurHashes          map[string]map[string]string           `json:"ImageBlurHashes,omitempty"`
	UserData                 *itemUserDataDTO                       `json:"UserData,omitempty"`
	SeriesID                 string                                 `json:"SeriesId,omitempty"`
	SeasonID                 string                                 `json:"SeasonId,omitempty"`
	SeasonName               string                                 `json:"SeasonName,omitempty"`
	SeriesName               string                                 `json:"SeriesName,omitempty"`
	SeriesPrimaryImageTag    string                                 `json:"SeriesPrimaryImageTag,omitempty"`
	ParentBackdropImageTags  []string                               `json:"ParentBackdropImageTags,omitzero"`
	ParentBackdropItemID     string                                 `json:"ParentBackdropItemId,omitempty"`
	ParentThumbImageTag      string                                 `json:"ParentThumbImageTag,omitempty"`
	ParentThumbItemID        string                                 `json:"ParentThumbItemId,omitempty"`
	ParentLogoItemID         string                                 `json:"ParentLogoItemId,omitempty"`
	ParentLogoImageTag       string                                 `json:"ParentLogoImageTag,omitempty"`
	ParentPrimaryImageItemID string                                 `json:"ParentPrimaryImageItemId,omitempty"`
	ParentPrimaryImageTag    string                                 `json:"ParentPrimaryImageTag,omitempty"`
	ParentID                 string                                 `json:"ParentId,omitempty"`
	SortName                 string                                 `json:"SortName,omitempty"`
	ForcedSortName           string                                 `json:"ForcedSortName,omitempty"`
	IndexNumber              *int                                   `json:"IndexNumber,omitempty"`
	ParentIndexNumber        *int                                   `json:"ParentIndexNumber,omitempty"`
	People                   []personDTO                            `json:"People,omitzero"`
	ChildCount               int                                    `json:"ChildCount,omitempty"`
	RecursiveItemCount       int                                    `json:"RecursiveItemCount,omitempty"`
	LocalTrailerCount        int                                    `json:"LocalTrailerCount,omitempty"`
	SpecialFeatureCount      int                                    `json:"SpecialFeatureCount,omitempty"`
	MovieCount               int                                    `json:"MovieCount,omitempty"`
	SeriesCount              int                                    `json:"SeriesCount,omitempty"`
	SeasonCount              int                                    `json:"SeasonCount,omitempty"`
	EpisodeCount             int                                    `json:"EpisodeCount,omitempty"`
	LockedFields             []string                               `json:"LockedFields,omitzero"`
	LockData                 bool                                   `json:"LockData,omitempty"`
	Chapters                 []map[string]any                       `json:"Chapters,omitzero"`
	Trickplay                map[string]map[string]trickplayInfoDTO `json:"Trickplay,omitempty"`
	MediaSourceCount         int                                    `json:"MediaSourceCount,omitempty"`
	MediaSources             []mediaSourceDTO                       `json:"MediaSources,omitzero"`
	MediaStreams             []mediaStreamDTO                       `json:"MediaStreams,omitzero"`
	Width                    int                                    `json:"Width,omitempty"`
	Height                   int                                    `json:"Height,omitempty"`
}

// jsonStringArray encodes a nil slice as [] instead of null. BackdropImageTags
// uses it because real Jellyfin always sends an array there, and Roku
// (BrightScript) clients index the field without checking for it, crashing
// right after login when it is absent or null. Image filters and
// ImageTypeLimit=0 still clear the field, so a nil slice is normalized at
// encode time rather than at every assignment.
type jsonStringArray []string

func (a jsonStringArray) MarshalJSON() ([]byte, error) {
	if a == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(a))
}

type itemUserDataDTO struct {
	PlayedPercentage      float64 `json:"PlayedPercentage,omitempty"`
	PlaybackPositionTicks int64   `json:"PlaybackPositionTicks"`
	Played                bool    `json:"Played"`
	IsFavorite            bool    `json:"IsFavorite"`
	UnplayedItemCount     int     `json:"UnplayedItemCount,omitempty"`
	PlayCount             int     `json:"PlayCount"`
	Key                   string  `json:"Key"`
	ItemID                string  `json:"ItemId"`
	LastPlayedDate        string  `json:"LastPlayedDate,omitempty"`
}

type namePairDTO struct {
	Name string `json:"Name"`
	ID   string `json:"Id,omitempty"`
}

type personDTO struct {
	ID              string `json:"Id"`
	Name            string `json:"Name"`
	Role            string `json:"Role,omitempty"`
	Type            string `json:"Type,omitempty"`
	PrimaryImageTag string `json:"PrimaryImageTag,omitempty"`
}

type virtualFolderDTO struct {
	Name               string               `json:"Name"`
	Locations          []string             `json:"Locations"`
	CollectionType     string               `json:"CollectionType,omitempty"`
	LibraryOptions     virtualLibraryOptDTO `json:"LibraryOptions"`
	ItemID             string               `json:"ItemId"`
	PrimaryImageItemID string               `json:"PrimaryImageItemId,omitempty"`
	RefreshProgress    float64              `json:"RefreshProgress"`
	RefreshStatus      string               `json:"RefreshStatus"`
}

type virtualLibraryOptDTO struct {
	Enabled                       bool     `json:"Enabled"`
	EnableRealtimeMonitor         bool     `json:"EnableRealtimeMonitor"`
	EnableInternetProviders       bool     `json:"EnableInternetProviders"`
	SaveLocalMetadata             bool     `json:"SaveLocalMetadata"`
	EnableAutomaticSeriesGrouping bool     `json:"EnableAutomaticSeriesGrouping"`
	PreferredMetadataLanguage     string   `json:"PreferredMetadataLanguage"`
	MetadataCountryCode           string   `json:"MetadataCountryCode"`
	SeasonZeroDisplayName         string   `json:"SeasonZeroDisplayName"`
	AutomaticRefreshIntervalDays  int      `json:"AutomaticRefreshIntervalDays"`
	EnableEmbeddedTitles          bool     `json:"EnableEmbeddedTitles"`
	EnableEmbeddedExtrasTitles    bool     `json:"EnableEmbeddedExtrasTitles"`
	EnableEmbeddedEpisodeInfos    bool     `json:"EnableEmbeddedEpisodeInfos"`
	TypeOptions                   []string `json:"TypeOptions"`
}

type searchHintResultDTO struct {
	SearchHints      []searchHintDTO `json:"SearchHints"`
	TotalRecordCount int             `json:"TotalRecordCount"`
}

type searchHintDTO struct {
	ItemID           string   `json:"ItemId"`
	ID               string   `json:"Id"`
	Name             string   `json:"Name"`
	Type             string   `json:"Type,omitempty"`
	ProductionYear   int      `json:"ProductionYear,omitempty"`
	RunTimeTicks     int64    `json:"RunTimeTicks,omitempty"`
	PrimaryImageTag  string   `json:"PrimaryImageTag,omitempty"`
	BackdropImageTag string   `json:"BackdropImageTag,omitempty"`
	Series           string   `json:"Series,omitempty"`
	Genres           []string `json:"Genres,omitempty"`
}

type playbackInfoResponseDTO struct {
	PlaySessionID string           `json:"PlaySessionId,omitempty"`
	MediaSources  []mediaSourceDTO `json:"MediaSources"`
	// ErrorCode is Jellyfin's PlaybackErrorCode. Clients show it to the viewer
	// instead of trying to play; see playbackErrorNoCompatibleStream.
	ErrorCode string `json:"ErrorCode,omitempty"`
}

// playbackErrorNoCompatibleStream is what Jellyfin answers, with a 200 and no
// media sources, when nothing the request could use is playable.
const playbackErrorNoCompatibleStream = "NoCompatibleStream"

// Jellyfin MediaStreamProtocol values for MediaSourceInfo.TranscodingSubProtocol.
// Jellyfin's default is http; Kotlin SDK clients require the field.
const (
	compatStreamProtocolHTTP = "http"
	compatStreamProtocolHLS  = "hls"
)

type mediaSourceDTO struct {
	SiloSeekReanchor                    bool              `json:"SiloSeekReanchor,omitzero"`
	Protocol                            string            `json:"Protocol,omitempty"`
	ID                                  string            `json:"Id"`
	Path                                string            `json:"Path,omitempty"`
	Type                                string            `json:"Type,omitempty"`
	Container                           string            `json:"Container,omitempty"`
	Size                                int64             `json:"Size,omitempty"`
	Name                                string            `json:"Name,omitempty"`
	IsRemote                            bool              `json:"IsRemote"`
	ETag                                string            `json:"ETag,omitempty"`
	RunTimeTicks                        int64             `json:"RunTimeTicks,omitempty"`
	ReadAtNativeFramerate               bool              `json:"ReadAtNativeFramerate"`
	IgnoreDts                           bool              `json:"IgnoreDts"`
	IgnoreIndex                         bool              `json:"IgnoreIndex"`
	GenPtsInput                         bool              `json:"GenPtsInput"`
	SupportsTranscoding                 bool              `json:"SupportsTranscoding"`
	SupportsDirectStream                bool              `json:"SupportsDirectStream"`
	SupportsDirectPlay                  bool              `json:"SupportsDirectPlay"`
	IsInfiniteStream                    bool              `json:"IsInfiniteStream"`
	UseMostCompatibleTranscodingProfile bool              `json:"UseMostCompatibleTranscodingProfile"`
	RequiresOpening                     bool              `json:"RequiresOpening"`
	RequiresClosing                     bool              `json:"RequiresClosing"`
	RequiresLooping                     bool              `json:"RequiresLooping"`
	SupportsProbing                     bool              `json:"SupportsProbing"`
	VideoType                           string            `json:"VideoType,omitempty"`
	HasSegments                         bool              `json:"HasSegments"`
	Formats                             []string          `json:"Formats"`
	RequiredHTTPHeaders                 map[string]string `json:"RequiredHttpHeaders"`
	MediaAttachments                    []map[string]any  `json:"MediaAttachments"`
	DirectStreamURL                     string            `json:"DirectStreamUrl,omitempty"`
	TranscodingURL                      string            `json:"TranscodingUrl,omitempty"`
	TranscodingSubProtocol              string            `json:"TranscodingSubProtocol"`
	TranscodingContainer                string            `json:"TranscodingContainer,omitempty"`
	Bitrate                             int               `json:"Bitrate,omitempty"`
	DefaultAudioStreamIndex             *int              `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubtitleStreamIndex          *int              `json:"DefaultSubtitleStreamIndex,omitempty"`
	MediaStreams                        []mediaStreamDTO  `json:"MediaStreams,omitzero"`
}

// MarshalJSON adds the flag labels Jellyfin sets on audio and subtitle streams
// (MediaStreamRepository) when the corresponding flag or undetermined language
// applies. Clients build track names from them (for example Wholphin shows
// "English SRT (null)" for an external track without LocalizedExternal), while
// omitting inactive labels avoids repeating ~160 B per track across streams.
func (s mediaStreamDTO) MarshalJSON() ([]byte, error) {
	type plain mediaStreamDTO
	if s.Type == compatStreamTypeAudio || s.Type == compatStreamTypeSubtitle {
		if s.IsDefault {
			s.LocalizedDefault = cmp.Or(s.LocalizedDefault, "Default")
		}
		if s.IsExternal {
			s.LocalizedExternal = cmp.Or(s.LocalizedExternal, "External")
		}
	}
	if s.Type == compatStreamTypeSubtitle {
		if s.Language == "" || strings.EqualFold(s.Language, "und") {
			s.LocalizedUndefined = cmp.Or(s.LocalizedUndefined, "Undefined")
		}
		if s.IsForced {
			s.LocalizedForced = cmp.Or(s.LocalizedForced, "Forced")
		}
		if s.IsHearingImpaired {
			s.LocalizedHearingImpaired = cmp.Or(s.LocalizedHearingImpaired, "Hearing Impaired")
		}
	}
	return json.Marshal(plain(s))
}

type mediaStreamDTO struct {
	Index                    int    `json:"Index"`
	Type                     string `json:"Type"`
	Codec                    string `json:"Codec,omitempty"`
	Language                 string `json:"Language,omitempty"`
	LocalizedLanguage        string `json:"LocalizedLanguage,omitempty"`
	LocalizedOriginal        string `json:"LocalizedOriginal,omitempty"`
	LocalizedUndefined       string `json:"LocalizedUndefined,omitempty"`
	LocalizedDefault         string `json:"LocalizedDefault,omitempty"`
	LocalizedForced          string `json:"LocalizedForced,omitempty"`
	LocalizedExternal        string `json:"LocalizedExternal,omitempty"`
	LocalizedHearingImpaired string `json:"LocalizedHearingImpaired,omitempty"`
	TimeBase                 string `json:"TimeBase,omitempty"`
	DisplayTitle             string `json:"DisplayTitle,omitempty"`
	Title                    string `json:"Title,omitempty"`
	IsDefault                bool   `json:"IsDefault"`
	IsExternal               bool   `json:"IsExternal"`
	IsForced                 bool   `json:"IsForced"`
	// IsOriginal is required by the Jellyfin 12 SDK models; Silo does not track
	// which audio track is the original language.
	IsOriginal             bool   `json:"IsOriginal"`
	IsHearingImpaired      bool   `json:"IsHearingImpaired"`
	IsTextSubtitleStream   bool   `json:"IsTextSubtitleStream"`
	SupportsExternalStream bool   `json:"SupportsExternalStream"`
	DeliveryURL            string `json:"DeliveryUrl,omitempty"`
	DeliveryMethod         string `json:"DeliveryMethod,omitempty"`
	Path                   string `json:"Path,omitempty"`
	IsExternalURL          *bool  `json:"IsExternalUrl,omitempty"`
	// IsInterlaced is a non-nullable bool in Jellyfin's MediaStream model and
	// required without a default by jellyfin-sdk-kotlin; IsAVC and IsAnamorphic
	// are nullable video-only flags and safely omitted when false.
	IsInterlaced       bool    `json:"IsInterlaced"`
	IsAVC              bool    `json:"IsAVC,omitempty"`
	IsAnamorphic       bool    `json:"IsAnamorphic,omitempty"`
	NalLengthSize      string  `json:"NalLengthSize,omitempty"`
	BitDepth           int     `json:"BitDepth,omitempty"`
	RefFrames          int     `json:"RefFrames,omitempty"`
	Profile            string  `json:"Profile,omitempty"`
	Level              int     `json:"Level,omitempty"`
	AspectRatio        string  `json:"AspectRatio,omitempty"`
	VideoRange         string  `json:"VideoRange,omitempty"`
	VideoRangeType     string  `json:"VideoRangeType,omitempty"`
	ColorRange         string  `json:"ColorRange,omitempty"`
	ColorPrimaries     string  `json:"ColorPrimaries,omitempty"`
	ColorSpace         string  `json:"ColorSpace,omitempty"`
	ColorTransfer      string  `json:"ColorTransfer,omitempty"`
	PixelFormat        string  `json:"PixelFormat,omitempty"`
	AudioSpatialFormat string  `json:"AudioSpatialFormat,omitempty"`
	AverageFrameRate   float64 `json:"AverageFrameRate,omitempty"`
	RealFrameRate      float64 `json:"RealFrameRate,omitempty"`
	ReferenceFrameRate float64 `json:"ReferenceFrameRate,omitempty"`
	Height             int     `json:"Height,omitempty"`
	Width              int     `json:"Width,omitempty"`
	ChannelLayout      string  `json:"ChannelLayout,omitempty"`
	Channels           int     `json:"Channels,omitempty"`
	BitRate            int     `json:"BitRate,omitempty"`
}

// trickplayInfoDTO is Jellyfin's TrickplayInfoDto: how one width of a media
// source's seek-bar previews is laid out. Interval is in milliseconds and
// Bandwidth in bits per second.
type trickplayInfoDTO struct {
	Width          int `json:"Width"`
	Height         int `json:"Height"`
	TileWidth      int `json:"TileWidth"`
	TileHeight     int `json:"TileHeight"`
	ThumbnailCount int `json:"ThumbnailCount"`
	Interval       int `json:"Interval"`
	Bandwidth      int `json:"Bandwidth"`
}
