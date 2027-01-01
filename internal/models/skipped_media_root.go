package models

import "time"

// SkippedRootSeriesInMovieLibrary marks a root of TV episodes inside a strict
// movie library. The movie match queue stops claiming files beneath it.
const SkippedRootSeriesInMovieLibrary = "series_in_movie_library"

// Reasons for files a scan leaves out because of their type. They are stored
// and returned by the admin API, so they must not change.
const (
	SkippedFileDVDVOB     = "dvd_vob"
	SkippedFileDiscImage  = "disc_image"
	SkippedFileRealMedia  = "realmedia"
	SkippedFileDiscStream = "disc_stream"
)

// SkippedFileReasons lists the reasons above. A row with one of them stands
// for one file, or for the parts of a disc in one folder. Its RootPath is that
// file or the first part, not the folder, which can be a skipped root itself.
var SkippedFileReasons = []string{SkippedFileDVDVOB, SkippedFileDiscImage, SkippedFileRealMedia, SkippedFileDiscStream}

// SkippedMediaRoot represents a media root that was skipped during scanning.
type SkippedMediaRoot struct {
	MediaFolderID  int
	RootPath       string
	Reason         string
	SampleFilePath string
	FileCount      int
	FirstSeenAt    time.Time
	LastSeenAt     time.Time
}
