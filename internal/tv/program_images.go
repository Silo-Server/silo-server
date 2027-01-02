package tv

// ProgramImageDirSource says where the folder program images are saved in
// comes from.
type ProgramImageDirSource string

const (
	// ProgramImageDirDefault is the folder in Silo's data directory.
	ProgramImageDirDefault ProgramImageDirSource = "default"
	// ProgramImageDirSetting is the one an administrator chose.
	ProgramImageDirSetting ProgramImageDirSource = "setting"
	// ProgramImageDirEnvironment is the one the server's environment names,
	// which the setting cannot change.
	ProgramImageDirEnvironment ProgramImageDirSource = "environment"
	// ProgramImageDirTemporary is a folder that goes when the server stops:
	// the one it should use could not be opened.
	ProgramImageDirTemporary ProgramImageDirSource = "temporary"
)

// ProgramImageStatus is how the server that answers saves program images now.
type ProgramImageStatus struct {
	// Running is false where the server saves none: live channels are not in
	// the build, or no folder could be opened.
	Running bool
	// Storage, Dir and DirSource are what is in use, and RestartRequired says
	// that the settings name others, which apply when the server restarts.
	Storage         ProgramImageStorage
	Dir             string
	DirSource       ProgramImageDirSource
	RestartRequired bool
	// DefaultDir is the folder an empty setting means, and DirLocked that the
	// environment names the folder.
	DefaultDir string
	DirLocked  bool
	// BucketAvailable is whether artwork is kept in a bucket.
	BucketAvailable bool
	// Images and Bytes are what is saved: on this server, or in the bucket.
	Images int
	Bytes  int64
}
