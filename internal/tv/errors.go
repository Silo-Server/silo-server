package tv

import "errors"

var (
	// ErrNotFound means no row has the id asked for.
	ErrNotFound = errors.New("tv: not found")
	// ErrStaleRevision means the row changed after the caller read it.
	ErrStaleRevision = errors.New("tv: revision changed")
	// ErrConflict means the write collides with an existing row: a source
	// already carries that channel, a channel already has a slot starting at
	// that time, or a channel already has a rule.
	ErrConflict = errors.New("tv: conflict")
	// ErrInvalidInput means the store refused a value: an unknown kind, origin
	// or ordering, a slot that does not end after it starts, or a reference to
	// a source, channel or file that does not exist.
	ErrInvalidInput = errors.New("tv: invalid input")
	// ErrScheduleInterrupted means every build attempt rolled back after
	// a program started, a file left the library or a database deadlock.
	// A later run can retry the same channel.
	ErrScheduleInterrupted = errors.New("tv: schedule rebuild interrupted")
	// ErrBusy means the server is doing as much schedule work for requests
	// as it does at once, or could not finish this piece in the time a
	// request has. Nothing was written, and the same call can be made again.
	ErrBusy = errors.New("tv: busy")
	// ErrTVDisabled means a build of every channel's timeline stopped part
	// way because TV channels were turned off.
	ErrTVDisabled = errors.New("tv: TV channels are turned off")
)
