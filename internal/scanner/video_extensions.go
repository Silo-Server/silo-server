package scanner

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/Silo-Server/silo-server/internal/mediacontainer"
)

// videoExtensions is the set of file extensions the movie and series scanner
// branches catalog (mediacontainer.VideoExtensions). Every decision about
// whether a path is a video file goes through this set (SupportsVideoFile,
// the library walk, ScanFile, extras classification, and scantrigger), so
// they cannot disagree, and a transcode node reading through the core admits
// the demuxers of the same list.
//
// Each entry is a container ffprobe identifies and the playback planner can
// direct play, remux, or transcode; playback.MimeFromExtension names a media
// type for every one of them.
var videoExtensions = mediacontainer.VideoExtensions()

// containerDemuxers names the ffprobe demuxer of the container each video
// extension stands for. ProbeFile reads a file with it when ffprobe only
// guessed another format (see confirmContainer).
//
// .m4v, .mpg and .mpeg have no entry: such a file may be a bare MPEG-4 or
// MPEG video stream, or an MPEG-TS, instead of the MP4 or MPEG-PS the
// extension suggests, and the demuxers for bare streams read any bytes at
// all, so no single demuxer settles what the file is.
var containerDemuxers = func() map[string]string {
	demuxers := make(map[string]string)
	for demuxer, extensions := range map[string]string{
		demuxerMatroska: ".mkv .webm",
		demuxerMOV:      ".mp4 .mov .3gp .3g2 .f4v",
		demuxerAVI:      ".avi .divx",
		demuxerMPEGTS:   ".ts .m2ts .mts",
		demuxerASF:      ".wmv .asf",
		demuxerFLV:      ".flv",
		demuxerOgg:      ".ogv .ogm",
	} {
		for _, ext := range strings.Fields(extensions) {
			demuxers[ext] = demuxer
		}
	}
	return demuxers
}()

// Reasons a file that looks like video is not cataloged. They are stored with
// each skipped file and are part of the admin API, so they must not change.
const (
	UnsupportedReasonDVDVOB     = "dvd_vob"
	UnsupportedReasonDiscImage  = "disc_image"
	UnsupportedReasonRealMedia  = "realmedia"
	UnsupportedReasonDiscStream = "disc_stream"
)

// unsupportedVideoExtensions names video formats the scanner recognizes but
// deliberately does not catalog, with the reason a skipped file is reported
// under.
var unsupportedVideoExtensions = map[string]string{
	// A DVD's VIDEO_TS folder splits each title into 1 GB VOB parts next to
	// menu VOBs. Cataloging VOBs one by one would turn every part and menu
	// into its own item.
	".vob": UnsupportedReasonDVDVOB,
	".iso": UnsupportedReasonDiscImage,
	// RealMedia seeks poorly and its codecs need a full transcode for every
	// client.
	".rm":   UnsupportedReasonRealMedia,
	".rmvb": UnsupportedReasonRealMedia,
}

// unsupportedReasonMessages explains each reason to an admin.
var unsupportedReasonMessages = map[string]string{
	UnsupportedReasonDVDVOB:    "DVD VOB files are not cataloged; remux the DVD title to a single file",
	UnsupportedReasonDiscImage: "Disc images are not cataloged; remux the disc title to a single file",
	UnsupportedReasonRealMedia: "RealMedia files are not cataloged",
	// Streams inside a Blu-ray or AVCHD disc folder.
	UnsupportedReasonDiscStream: "Blu-ray and AVCHD disc folders (BDMV/STREAM) are not cataloged; remux the disc title to a single file",
}

// UnsupportedReasonMessage returns the admin-facing explanation of an
// unsupported-file reason, or "" for an unknown one.
func UnsupportedReasonMessage(reason string) string {
	return unsupportedReasonMessages[reason]
}

// unsupportedReasonLabels are the short names the admin web shows for each
// reason, so a search for the text on screen finds its rows.
var unsupportedReasonLabels = map[string]string{
	UnsupportedReasonDVDVOB:     "DVD VOB",
	UnsupportedReasonDiscImage:  "Disc image",
	UnsupportedReasonRealMedia:  "RealMedia",
	UnsupportedReasonDiscStream: "Blu-ray or AVCHD folder",
}

// unsupportedReasonsMatching returns the reasons whose code, label or message
// contains search, ignoring case.
func unsupportedReasonsMatching(search string) []string {
	search = strings.ToLower(search)
	reasons := []string{}
	for reason, message := range unsupportedReasonMessages {
		if strings.Contains(reason, search) ||
			strings.Contains(strings.ToLower(unsupportedReasonLabels[reason]), search) ||
			strings.Contains(strings.ToLower(message), search) {
			reasons = append(reasons, reason)
		}
	}
	sort.Strings(reasons)
	return reasons
}

// UnsupportedFile is a file that looks like video but that the scanner does
// not catalog, such as a DVD VOB or a RealMedia file.
type UnsupportedFile struct {
	Path string
	// Reason is one of the UnsupportedReason constants.
	Reason string
}

// hiddenFileSkipReason is logged for a hidden video file (SkippedFileName).
const hiddenFileSkipReason = "hidden files, such as macOS ._ files, are not cataloged"

// SupportsVideoFile reports whether the given path is a video file the
// scanner catalogs: it uses a recognized video extension, is not hidden
// (SkippedFileName), and is not a stream inside a disc folder structure.
func SupportsVideoFile(filePath string) bool {
	return videoExtensions[strings.ToLower(filepath.Ext(filePath))] && !SkippedFileName(filePath) && !inDiscStreamDir(filePath)
}

// unsupportedVideoFileReason returns the reason a file that looks like video
// is not cataloged because of its type, as one of the UnsupportedReason
// constants. It returns "" for supported video files, for hidden files
// (SkippedFileName), and for files that do not look like video at all.
func unsupportedVideoFileReason(filePath string) string {
	if SkippedFileName(filePath) {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	if videoExtensions[ext] {
		if inDiscStreamDir(filePath) {
			return UnsupportedReasonDiscStream
		}
		return ""
	}
	return unsupportedVideoExtensions[ext]
}

// isHiddenVideoFile reports whether filePath is a hidden (dot-prefixed) file
// carrying a recognized or unsupported video extension.
func isHiddenVideoFile(filePath string) bool {
	if !SkippedFileName(filePath) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	return videoExtensions[ext] || unsupportedVideoExtensions[ext] != ""
}

// inDiscStreamDir reports whether filePath sits directly in a BDMV/STREAM
// directory. A Blu-ray or AVCHD disc folder stores the main feature as
// several .m2ts clips alongside menus and extras; only the disc's playlists
// say how they fit together, so cataloging the clips one by one would create
// an item per clip.
func inDiscStreamDir(filePath string) bool {
	dir := filepath.Dir(filePath)
	return strings.EqualFold(filepath.Base(dir), "STREAM") &&
		strings.EqualFold(filepath.Base(filepath.Dir(dir)), "BDMV")
}
