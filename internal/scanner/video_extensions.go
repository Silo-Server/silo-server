package scanner

import (
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/models"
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

// unsupportedVideoExtensions names video formats the scanner recognizes but
// deliberately does not catalog, with the reason a skipped file is recorded
// under.
var unsupportedVideoExtensions = map[string]string{
	// A DVD's VIDEO_TS folder splits each title into 1 GB VOB parts next to
	// menu VOBs. Cataloging VOBs one by one would turn every part and menu
	// into its own item.
	".vob": models.SkippedFileDVDVOB,
	".iso": models.SkippedFileDiscImage,
	// RealMedia seeks poorly and its codecs need a full transcode for every
	// client.
	".rm":   models.SkippedFileRealMedia,
	".rmvb": models.SkippedFileRealMedia,
}

// unsupportedVideoMessages explains each reason in logs and scan errors.
var unsupportedVideoMessages = map[string]string{
	models.SkippedFileDVDVOB:    "DVD VOB files are not cataloged; remux the DVD title to a single file",
	models.SkippedFileDiscImage: "disc images are not cataloged; remux the disc title to a single file",
	models.SkippedFileRealMedia: "RealMedia files are not cataloged",
	// Streams inside a Blu-ray or AVCHD disc folder.
	models.SkippedFileDiscStream: "Blu-ray and AVCHD disc folders (BDMV/STREAM) are not cataloged; remux the disc title to a single file",
	hiddenFileSkipReason:         "hidden files, such as macOS ._ files, are not cataloged",
}

// hiddenFileSkipReason marks a hidden video file (SkippedFileName). Scans log
// it but don't record it.
const hiddenFileSkipReason = "hidden_file"

// SupportsVideoFile reports whether the given path is a video file the
// scanner catalogs: it uses a recognized video extension, is not hidden
// (SkippedFileName), and is not a stream inside a disc folder structure.
func SupportsVideoFile(filePath string) bool {
	return videoExtensions[strings.ToLower(filepath.Ext(filePath))] && !SkippedFileName(filePath) && !inDiscStreamDir(filePath)
}

// unsupportedVideoFileReason returns why a file that looks like video is not
// cataloged, as a key of unsupportedVideoMessages. It returns "" for supported
// video files and for files that do not look like video at all.
func unsupportedVideoFileReason(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	reason := unsupportedVideoExtensions[ext]
	switch {
	case reason == "" && !videoExtensions[ext]:
		return ""
	case SkippedFileName(filePath):
		return hiddenFileSkipReason
	case reason == "" && inDiscStreamDir(filePath):
		return models.SkippedFileDiscStream
	}
	return reason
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
