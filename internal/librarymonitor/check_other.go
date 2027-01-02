//go:build !linux

package librarymonitor

import (
	"context"
	"errors"
	"time"
)

var errWatchLimit = errors.New("inotify limit reached")

type folderWatch struct{}

func newFolderWatch(string) (*folderWatch, error) { return nil, errUnsupportedPlatform }

func (*folderWatch) close() {}

func (*folderWatch) changed(context.Context, time.Duration) (bool, error) {
	return false, errUnsupportedPlatform
}
