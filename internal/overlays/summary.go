package overlays

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// Summary reuses the API-facing overlay summary shape.
type Summary = models.OverlaySummary

// BuildSummary derives a compact overlay summary from the best available file.
func BuildSummary(files []*models.MediaFile) *Summary {
	best := bestFile(files)
	if best == nil {
		return nil
	}
	return summarize(best, detectMultiSub(best))
}

// StoredFile is one file's overlay inputs as stored in media_files. Its track
// columns stay encoded so BuildStoredSummary decodes only the fields this
// package reads, and its subtitle columns reduce to whether any track exists.
type StoredFile struct {
	FilePath      string
	Resolution    string
	HDR           bool
	CodecVideo    string
	CodecAudio    string
	AudioChannels int
	Container     string
	EditionKey    string
	VideoTracks   []byte // video_tracks JSON
	AudioTracks   []byte // audio_tracks JSON
	HasSubtitles  bool   // any embedded or external subtitle track
}

// storedVideoTrack and storedAudioTrack hold the track fields this package
// reads, under their models JSON names. Decoding the full models types was a
// card list's largest CPU cost: models.VideoTrack decodes every probe field
// twice to record which keys were present.
type storedVideoTrack struct {
	Codec          string `json:"codec"`
	DolbyVision    string `json:"dolby_vision"`
	DVProfile      int    `json:"dv_profile"`
	HDR10Plus      bool   `json:"hdr10_plus"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	AspectRatio    string `json:"aspect_ratio"`
	VideoRangeType string `json:"video_range_type"`
	ColorTransfer  string `json:"color_transfer"`
}

type storedAudioTrack struct {
	Title         string `json:"title"`
	EmbeddedTitle string `json:"embedded_title"`
	Language      string `json:"language"`
	Codec         string `json:"codec"`
	Profile       string `json:"profile"`
	Channels      int    `json:"channels"`
	Default       bool   `json:"default"`
}

// BuildStoredSummary is BuildSummary for a single stored file.
func BuildStoredSummary(stored *StoredFile) (*Summary, error) {
	file := models.MediaFile{
		FilePath:      stored.FilePath,
		Resolution:    stored.Resolution,
		HDR:           stored.HDR,
		CodecVideo:    stored.CodecVideo,
		CodecAudio:    stored.CodecAudio,
		AudioChannels: stored.AudioChannels,
		Container:     stored.Container,
		EditionKey:    stored.EditionKey,
	}
	if len(stored.VideoTracks) > 0 {
		var tracks []storedVideoTrack
		if err := json.Unmarshal(stored.VideoTracks, &tracks); err != nil {
			return nil, fmt.Errorf("decoding video tracks: %w", err)
		}
		file.VideoTracks = make([]models.VideoTrack, len(tracks))
		for i, t := range tracks {
			file.VideoTracks[i] = models.VideoTrack{
				Codec: t.Codec, DolbyVision: t.DolbyVision, DVProfile: t.DVProfile, HDR10Plus: t.HDR10Plus,
				Width: t.Width, Height: t.Height, AspectRatio: t.AspectRatio,
				VideoRangeType: t.VideoRangeType, ColorTransfer: t.ColorTransfer,
			}
		}
	}
	if len(stored.AudioTracks) > 0 {
		var tracks []storedAudioTrack
		if err := json.Unmarshal(stored.AudioTracks, &tracks); err != nil {
			return nil, fmt.Errorf("decoding audio tracks: %w", err)
		}
		file.AudioTracks = make([]models.AudioTrack, len(tracks))
		for i, t := range tracks {
			file.AudioTracks[i] = models.AudioTrack{
				Title: t.Title, EmbeddedTitle: t.EmbeddedTitle, Language: t.Language, Codec: t.Codec,
				Profile: t.Profile, Channels: t.Channels, Default: t.Default,
			}
		}
	}
	return summarize(&file, stored.HasSubtitles), nil
}

func summarize(best *models.MediaFile, multiSub bool) *Summary {
	summary := &Summary{
		Resolution:    normalizeResolution(best.Resolution),
		HDR:           normalizeHDR(best),
		Audio:         normalizeAudio(best),
		AudioChannels: normalizeAudioChannels(best),
		VideoCodec:    normalizeVideoCodec(best),
		Container:     normalizeContainer(best.Container),
		AspectRatio:   normalizeAspectRatio(best),
		ReleaseType:   normalizeReleaseType(best.FilePath),
		Edition:       normalizeEdition(best.EditionKey),
		MultiAudio:    detectMultiAudio(best),
		MultiSub:      multiSub,
	}
	if summary.Resolution == "" &&
		summary.HDR == "" &&
		summary.Audio == "" &&
		summary.AudioChannels == "" &&
		summary.VideoCodec == "" &&
		summary.Container == "" &&
		summary.AspectRatio == "" &&
		summary.ReleaseType == "" &&
		summary.Edition == "" &&
		!summary.MultiAudio &&
		!summary.MultiSub {
		return nil
	}
	return summary
}

func bestFile(files []*models.MediaFile) *models.MediaFile {
	var best *models.MediaFile
	bestRes := -1
	bestRange := -1
	for _, file := range files {
		if file == nil {
			continue
		}
		res := resolutionRank(file.Resolution)
		rng := rangeRank(file)
		if best == nil || res > bestRes || (res == bestRes && rng > bestRange) ||
			(res == bestRes && rng == bestRange && precedesInOverlay(file, best)) {
			best = file
			bestRes = res
			bestRange = rng
		}
	}
	return best
}

// Match SQL's ascending order for both IDs. Scanned NULLs are empty strings.
// Keep input order within each episode. Scanner lists already use file ID
// order, even for projections without IDs. Audiobook detail uses part order.
func precedesInOverlay(a, b *models.MediaFile) bool {
	if a.ContentID != b.ContentID {
		return a.ContentID != "" && (b.ContentID == "" || a.ContentID < b.ContentID)
	}
	return a.EpisodeID != "" && (b.EpisodeID == "" || a.EpisodeID < b.EpisodeID)
}

// rangeRank orders files with equal resolution by the richness of their
// dynamic-range metadata so a Dolby Vision version is not masked by a
// first-scanned file that only carries the bare HDR boolean (e.g. a stale
// pre-DV probe row).
func rangeRank(file *models.MediaFile) int {
	if hasDolbyVision(file.VideoTracks) {
		return 3
	}
	if hdrTypeFromTracks(file.VideoTracks) != "" {
		return 2
	}
	if file.HDR {
		return 1
	}
	return 0
}

// hasDolbyVision reports whether any track carries Dolby Vision metadata.
// Probed rows set DolbyVision and DVProfile together, but seeded/imported
// rows may carry only dv_profile or a DOVI* video_range_type.
func hasDolbyVision(tracks []models.VideoTrack) bool {
	for _, track := range tracks {
		if track.DolbyVision != "" || track.DVProfile > 0 ||
			strings.HasPrefix(track.VideoRangeType, "DOVI") {
			return true
		}
	}
	return false
}

func normalizeResolution(value string) string {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	switch cleaned {
	case "":
		return ""
	case "4k", "uhd":
		return "2160p"
	default:
		return cleaned
	}
}

func resolutionRank(value string) int {
	normalized := normalizeResolution(value)
	if normalized == "" {
		return 0
	}
	if before, ok := strings.CutSuffix(normalized, "p"); ok {
		numeric := before
		if rank, err := strconv.Atoi(numeric); err == nil {
			return rank
		}
	}
	return 0
}

func normalizeHDR(file *models.MediaFile) string {
	hasDV := hasDolbyVision(file.VideoTracks)
	hdrType := hdrTypeFromTracks(file.VideoTracks)

	switch {
	case hasDV && hdrType != "":
		return "DV " + hdrType
	case hasDV:
		return "DV"
	case hdrType != "":
		return hdrType
	case file.HDR:
		return "HDR"
	default:
		return ""
	}
}

// hdrTypeFromTracks distinguishes HDR variants from the scanner-derived
// video_range_type enum (HDR10, HDR10Plus, HLG, DOVIWith*) with color
// transfer as a fallback, so rows without probed color metadata (e.g.
// catalog-seeded imports) still resolve. Keep in sync with trackHdrType in
// web/src/lib/videoRange.ts.
func hdrTypeFromTracks(tracks []models.VideoTrack) string {
	for _, track := range tracks {
		rangeType := strings.TrimSpace(track.VideoRangeType)
		switch {
		case track.HDR10Plus || strings.Contains(rangeType, "HDR10Plus"):
			return "HDR10+"
		case rangeType == "HDR10" || strings.HasSuffix(rangeType, "WithHDR10"):
			return "HDR10"
		case rangeType == "HLG" || strings.HasSuffix(rangeType, "WithHLG"):
			return "HLG"
		}
		ct := strings.ToLower(track.ColorTransfer)
		switch {
		case strings.Contains(ct, "smpte2084"):
			return "HDR10"
		case strings.Contains(ct, "arib-std-b67"):
			return "HLG"
		}
	}
	return ""
}

func normalizeAudio(file *models.MediaFile) string {
	var hasDefault bool
	for _, track := range file.AudioTracks {
		if track.Default {
			hasDefault = true
			if label := audioTrackLabel(track); label != "" {
				return label
			}
		}
	}
	// If the default track has no label, try the file codec before other tracks.
	if hasDefault {
		if label := normalizeAudioCandidates(file.CodecAudio); label != "" {
			return label
		}
	}
	for _, track := range file.AudioTracks {
		if label := audioTrackLabel(track); label != "" {
			return label
		}
	}
	return normalizeAudioCandidates(file.CodecAudio)
}

const audioAtmos = "Atmos"

// A conversion can keep the old track title. Let a title refine a known
// codec only when the two formats are compatible.
func audioTrackLabel(track models.AudioTrack) string {
	// A DTS core track can keep the title of its DTS:X source. Only the
	// matching stream's FFprobe profile confirms the extension.
	if strings.EqualFold(strings.TrimSpace(track.Codec), "dts") {
		switch strings.ToUpper(strings.TrimSpace(track.Profile)) {
		case "DTS-HD MA + DTS:X", "DTS-HD MA + DTS:X IMAX", "DTS-HD HRA + DTS:X", "DTS-HD HRA + DTS:X IMAX":
			return "DTS:X"
		}
	}
	if strings.Contains(strings.ToLower(track.Profile), "atmos") {
		return audioAtmos
	}
	codec := normalizeAudioCandidates(track.Codec)
	title := normalizeAudioCandidates(track.Title, track.EmbeddedTitle)
	switch codec {
	case "":
		return title
	case "DTS":
		if title == "DTS-HD" {
			return title
		}
	case "EAC3", "TrueHD":
		if title == audioAtmos {
			return title
		}
	}
	return codec
}

func normalizeAudioCandidates(candidates ...string) string {
	for _, candidate := range candidates {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		switch {
		case lower == "":
			continue
		case strings.Contains(lower, "atmos"):
			return audioAtmos
		case strings.Contains(lower, "truehd"):
			return "TrueHD"
		case strings.Contains(lower, "dts-hd"), strings.Contains(lower, "dts:x"), strings.Contains(lower, "dtsx"):
			return "DTS-HD"
		case strings.Contains(lower, "dts"):
			return "DTS"
		case strings.Contains(lower, "eac3"), strings.Contains(lower, "e-ac-3"), strings.Contains(lower, "dd+"):
			return "EAC3"
		case strings.Contains(lower, "ac3"), strings.Contains(lower, "ac-3"):
			return "AC3"
		case strings.Contains(lower, "aac"):
			return "AAC"
		case strings.Contains(lower, "flac"):
			return "FLAC"
		}
	}
	return ""
}

// normalizeReleaseType delegates to subtitles.ParseReleaseSource so the badge
// label uses the same word-boundary-enforced regex as the rest of the system,
// avoiding false positives like "dvd" matching paths containing "goodvideos".
func normalizeReleaseType(path string) string {
	source := subtitles.ParseReleaseSource(path)
	if source == "" {
		return ""
	}
	switch strings.ToLower(source) {
	case "webdl", "web-dl":
		return "WEB-DL"
	case "bluray", "bdrip", "brrip":
		return "BluRay"
	case "dvdrip":
		return "DVD"
	case "hdtv":
		return "HDTV"
	case "webrip":
		return "WEBRip"
	case "remux":
		return "REMUX"
	default:
		return source
	}
}

func normalizeEdition(key string) string {
	return naming.EditionDisplayLabel(key)
}

func normalizeVideoCodec(file *models.MediaFile) string {
	candidate := file.CodecVideo
	for _, t := range file.VideoTracks {
		if t.Codec != "" {
			candidate = t.Codec
			break
		}
	}
	switch strings.ToLower(strings.TrimSpace(candidate)) {
	case "":
		return ""
	case "hevc", "h265", "h.265", "x265":
		return "H.265"
	case "h264", "h.264", "avc", "x264":
		return "H.264"
	case "av1":
		return "AV1"
	case "vp9":
		return "VP9"
	case "mpeg4", "xvid":
		return "MPEG-4"
	case "mpeg2video":
		return "MPEG-2"
	case "vc1":
		return "VC-1"
	default:
		return strings.ToUpper(candidate)
	}
}

func normalizeAudioChannels(file *models.MediaFile) string {
	// Prefer the default audio track when present, else the highest channel
	// count among the remaining tracks, else fall back to the file-level
	// AudioChannels column. The two-pass structure avoids a corner case where
	// a default track with Channels==0 is shadowed by a higher-count
	// non-default track that appears earlier in the slice.
	for _, t := range file.AudioTracks {
		if t.Default && t.Channels > 0 {
			return audioChannelsLabel(t.Channels)
		}
	}
	best := 0
	for _, t := range file.AudioTracks {
		if t.Channels > best {
			best = t.Channels
		}
	}
	if best == 0 {
		best = file.AudioChannels
	}
	return audioChannelsLabel(best)
}

func audioChannelsLabel(best int) string {
	switch {
	case best <= 0:
		return ""
	case best == 1:
		return "Mono"
	case best == 2:
		return "Stereo"
	case best == 6:
		return "5.1"
	case best == 7:
		return "6.1"
	case best == 8:
		return "7.1"
	default:
		return strconv.Itoa(best) + "ch"
	}
}

func normalizeContainer(container string) string {
	c := strings.ToLower(strings.TrimSpace(container))
	if c == "" {
		return ""
	}
	return strings.ToUpper(c)
}

func normalizeAspectRatio(file *models.MediaFile) string {
	for _, t := range file.VideoTracks {
		if ratio := canonicalAspectRatio(t.AspectRatio); ratio != "" {
			return ratio
		}
		if t.Width > 0 && t.Height > 0 {
			return ratioFromDimensions(t.Width, t.Height)
		}
	}
	return ""
}

// canonicalAspectRatio normalizes the probed aspect ratio string. FFprobe
// commonly emits values like "16:9", "239:100", or "2.39:1"; we coerce
// the most common cinema ratios to a stable display form.
func canonicalAspectRatio(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return ""
	}
	num, err1 := strconv.ParseFloat(parts[0], 64)
	den, err2 := strconv.ParseFloat(parts[1], 64)
	if err1 != nil || err2 != nil || den == 0 {
		return ""
	}
	ratio := num / den
	return formatRatio(ratio)
}

func ratioFromDimensions(width, height int) string {
	if height == 0 {
		return ""
	}
	return formatRatio(float64(width) / float64(height))
}

// formatRatio maps a numeric aspect ratio to its canonical display string.
// Values within 0.02 of a known ratio snap to the named form; everything
// else is rounded to two decimals as "X.YZ:1".
func formatRatio(r float64) string {
	const tol = 0.02
	switch {
	case math.Abs(r-4.0/3.0) <= tol:
		return "4:3"
	case math.Abs(r-16.0/9.0) <= tol:
		return "16:9"
	case math.Abs(r-16.0/10.0) <= tol:
		return "16:10"
	case math.Abs(r-1.85) <= tol:
		return "1.85:1"
	case math.Abs(r-2.0) <= tol:
		return "2:1"
	case math.Abs(r-2.20) <= tol:
		return "2.20:1"
	case math.Abs(r-2.35) <= tol:
		return "2.35:1"
	case math.Abs(r-2.39) <= tol, math.Abs(r-2.40) <= tol:
		return "2.39:1"
	case math.Abs(r-2.76) <= tol:
		return "2.76:1"
	}
	if r <= 0 {
		return ""
	}
	return strconv.FormatFloat(r, 'f', 2, 64) + ":1"
}

// detectMultiAudio returns true when the file has audio tracks in at least
// two distinct languages (ignoring "und"/empty). Commentary tracks tagged
// with the same primary language do not count.
func detectMultiAudio(file *models.MediaFile) bool {
	seen := make(map[string]struct{}, 2)
	for _, t := range file.AudioTracks {
		lang := strings.ToLower(strings.TrimSpace(t.Language))
		if lang == "" || lang == "und" {
			continue
		}
		seen[lang] = struct{}{}
		if len(seen) >= 2 {
			return true
		}
	}
	return false
}

// detectMultiSub returns true when the file has at least one subtitle track,
// embedded or external.
func detectMultiSub(file *models.MediaFile) bool {
	return len(file.SubtitleTracks) > 0 || len(file.ExternalSubtitles) > 0
}
