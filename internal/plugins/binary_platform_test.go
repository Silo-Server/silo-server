package plugins

import (
	"bytes"
	"debug/elf"
	"testing"
)

// Reporting a FreeBSD build as linux makes a FreeBSD server refuse its own
// plugins and a Linux server run FreeBSD ones.
func TestBinaryPlatformTellsFreeBSDFromLinux(t *testing.T) {
	for _, tc := range []struct {
		name  string
		osabi elf.OSABI
		want  string
	}{
		{"freebsd", elf.ELFOSABI_FREEBSD, "freebsd/amd64"},
		{"linux as Go links it", elf.ELFOSABI_NONE, "linux/amd64"},
		// GNU linkers mark a binary that uses GNU extensions.
		{"linux with GNU extensions", elf.ELFOSABI_LINUX, "linux/amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			goos, goarch, ok := binaryPlatformOf(bytes.NewReader(elfHeader(tc.osabi, elf.EM_X86_64)))
			if got := goos + "/" + goarch; !ok || got != tc.want {
				t.Fatalf("binaryPlatformOf() = %s, %t; want %s", got, ok, tc.want)
			}
		})
	}
}
