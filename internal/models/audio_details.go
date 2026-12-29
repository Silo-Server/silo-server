package models

import "time"

// AudioFileDetailsVersion is the AudioFileDetails.Version the probe writes
// now. Raise it when the probe changes what it records, so that the next
// library scan probes audiobook parts recorded under an older version again.
const AudioFileDetailsVersion = 1

// AudioFileDetails is what a probe read about an audio-only file beyond the
// flat media_files columns (media_files.audio_details), read the way
// Audiobookshelf's prober reads it. The audiobook scanner fills it; the
// Audiobookshelf-compatible API reports it per audio file. A nil value means
// the file has not been probed since the column was added.
type AudioFileDetails struct {
	// Version is the AudioFileDetailsVersion the probe wrote; 0 before
	// versions were recorded.
	Version int `json:"version,omitempty"`
	// Format is ffprobe's format_long_name, e.g. "MP2/3 (MPEG audio layer 2/3)",
	// or "Unknown" without one.
	Format string `json:"format,omitempty"`
	// BitRate is the default audio stream's bit rate in bits per second.
	BitRate int64 `json:"bit_rate,omitempty"`
	// TimeBase is the default audio stream's time base, e.g. "1/44100".
	TimeBase string `json:"time_base,omitempty"`
	// ChannelLayout is the default audio stream's layout as ffprobe names it
	// ("mono", "stereo", "5.1"), without a "(side)" qualifier; empty when
	// ffprobe names none, as for most WAV files.
	ChannelLayout string `json:"channel_layout,omitempty"`
	// Language is the default audio stream's language tag as written.
	Language string `json:"language,omitempty"`
	// EmbeddedCoverArt is the codec of the file's attached picture ("mjpeg",
	// "png"), empty without one.
	EmbeddedCoverArt string `json:"embedded_cover_art,omitempty"`
	// Tags holds the file's tags named in AudioMetaTagSources, keyed by the
	// lower-cased tag name: its format tags, or the default audio stream's
	// when the format has none (as an Ogg file's Vorbis comments are).
	Tags map[string]string `json:"tags,omitempty"`
}

// AudioMetaTagSource names one Audiobookshelf meta tag and the format tags it
// is read from, in order of preference (lower-cased ffprobe tag names).
type AudioMetaTagSource struct {
	Key     string
	Sources []string
}

// AudioMetaTagSources lists the format tags Audiobookshelf reports per audio
// file (its AudioMetaTags) and the tags each is read from. The scanner keeps
// only these tags in AudioFileDetails.Tags, which bounds what is stored.
var AudioMetaTagSources = []AudioMetaTagSource{
	{Key: "tagAlbum", Sources: []string{"album", "talb", "tal"}},
	{Key: "tagAlbumSort", Sources: []string{"album-sort", "tsoa"}},
	{Key: "tagArtist", Sources: []string{"artist", "tpe1", "tp1"}},
	{Key: "tagArtistSort", Sources: []string{"artist-sort", "tsop"}},
	{Key: "tagGenre", Sources: []string{"genre", "tcon", "tco"}},
	{Key: "tagTitle", Sources: []string{"title", "tit2", "tt2"}},
	{Key: "tagTitleSort", Sources: []string{"title-sort", "tsot"}},
	{Key: "tagSeries", Sources: []string{"series", "show", "mvnm"}},
	{Key: "tagSeriesPart", Sources: []string{"series-part", "episode_id", "mvin", "part"}},
	{Key: "tagGrouping", Sources: []string{"grouping", "grp1"}},
	{Key: "tagTrack", Sources: []string{"track", "trck", "trk"}},
	{Key: "tagDisc", Sources: []string{"discnumber", "disc", "disk", "tpos", "tpa"}},
	{Key: "tagSubtitle", Sources: []string{"subtitle", "tit3", "tt3"}},
	{Key: "tagAlbumArtist", Sources: []string{"albumartist", "album_artist", "tpe2"}},
	{Key: "tagDate", Sources: []string{"date", "tyer", "tye"}},
	{Key: "tagComposer", Sources: []string{"composer", "tcom", "tcm"}},
	{Key: "tagPublisher", Sources: []string{"publisher", "tpub", "tpb"}},
	{Key: "tagComment", Sources: []string{"comment", "comm", "com"}},
	{Key: "tagDescription", Sources: []string{"description", "desc"}},
	{Key: "tagEncoder", Sources: []string{"encoder", "tsse", "tss"}},
	{Key: "tagEncodedBy", Sources: []string{"encoded_by", "tenc", "ten"}},
	{Key: "tagIsbn", Sources: []string{"isbn"}},
	{Key: "tagLanguage", Sources: []string{"language", "lang"}},
	{Key: "tagASIN", Sources: []string{"asin", "audible_asin"}},
	{Key: "tagItunesId", Sources: []string{"itunes-id"}},
	{Key: "tagPodcastType", Sources: []string{"podcast-type"}},
	{Key: "tagEpisodeType", Sources: []string{"episode-type"}},
	{Key: "tagOverdriveMediaMarker", Sources: []string{"overdrive mediamarkers"}},
	{Key: "tagOriginalYear", Sources: []string{"originalyear"}},
	{Key: "tagReleaseCountry", Sources: []string{"musicbrainz album release country", "releasecountry"}},
	{Key: "tagReleaseType", Sources: []string{"musicbrainz album type", "releasetype", "musicbrainz_albumtype"}},
	{Key: "tagReleaseStatus", Sources: []string{"musicbrainz album status", "releasestatus", "musicbrainz_albumstatus"}},
	{Key: "tagISRC", Sources: []string{"tsrc", "isrc"}},
	{Key: "tagMusicBrainzTrackId", Sources: []string{"musicbrainz release track id", "musicbrainz_releasetrackid"}},
	{Key: "tagMusicBrainzAlbumId", Sources: []string{"musicbrainz album id", "musicbrainz_albumid"}},
	{Key: "tagMusicBrainzAlbumArtistId", Sources: []string{"musicbrainz album artist id", "musicbrainz_albumartistid"}},
	{Key: "tagMusicBrainzArtistId", Sources: []string{"musicbrainz artist id", "musicbrainz_artistid"}},
}

// AudiobookFileStats summarizes an audiobook's active files for protocol
// adapters. It is a transient overlay loaded with a listing, never stored.
type AudiobookFileStats struct {
	// RootPath is the book's folder, or its file for a loose single-file book
	// (RootIsFile).
	RootPath   string
	RootIsFile bool
	// MediaFolderID is the library the summarized files belong to.
	MediaFolderID int
	// NumFiles counts the book's audio files and Size sums their bytes.
	NumFiles int
	Size     int64
	// NumChapters counts the chapters stored on the book's files.
	NumChapters int
	// NewestModifiedAt and OldestModifiedAt bound the files' mtimes.
	NewestModifiedAt time.Time
	OldestModifiedAt time.Time
	// ScannedAt is when a scan last wrote one of the files.
	ScannedAt time.Time
}

// AudiobookSeriesMembership captures a book's membership in an audiobook
// series and its optional sequence number within that series.
type AudiobookSeriesMembership struct {
	Name  string
	Index *float64
	// Key is LOWER(series_name) as the database computes it: the series
	// identity the ABS surface groups, filters, and looks up by.
	Key string
}
