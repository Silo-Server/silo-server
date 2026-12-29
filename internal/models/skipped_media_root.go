package models

import "time"

// SkippedRootSeriesInMovieLibrary marks a root of TV episodes inside a strict
// movie library. The movie match queue stops claiming files beneath it.
const SkippedRootSeriesInMovieLibrary = "series_in_movie_library"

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
