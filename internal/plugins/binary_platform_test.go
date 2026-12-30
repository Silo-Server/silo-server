package plugins

import (
	"bytes"
	"debug/elf"
	"testing"
)

// A FreeBSD build used to be reported as linux, so a FreeBSD server refused
// its own plugins and a Linux server ran FreeBSD ones.
func TestBinaryPlatformTellsFreeBSDFromLinux(t *testing.T) {
	for _, tc := range []struct {
		name    string
		osabi   elf.OSABI
		machine elf.Machine
		want    string
	}{
		{"freebsd amd64", elf.ELFOSABI_FREEBSD, elf.EM_X86_64, "freebsd/amd64"},
		{"freebsd arm64", elf.ELFOSABI_FREEBSD, elf.EM_AARCH64, "freebsd/arm64"},
		{"linux as Go links it", elf.ELFOSABI_NONE, elf.EM_X86_64, "linux/amd64"},
		// GNU linkers mark a binary that uses GNU extensions.
		{"linux with GNU extensions", elf.ELFOSABI_LINUX, elf.EM_X86_64, "linux/amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make([]byte, 64)
			copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, byte(tc.osabi)})
			header[16], header[18], header[20], header[52] = 2, byte(tc.machine), 1, 64
			goos, goarch, ok := binaryPlatformOf(bytes.NewReader(header))
			if got := goos + "/" + goarch; !ok || got != tc.want {
				t.Fatalf("binaryPlatformOf() = %s, %t; want %s", got, ok, tc.want)
			}
		})
	}
}
