package subtitlefont

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"

	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/sfnt"
)

// A renderer that only draws a collection's first face gets the region it
// asked for, whichever way it reads the file.
func TestOpenPutsTheRegionsFaceFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cjk.ttc")
	source := collection("Noto Sans CJK JP", "Noto Sans CJK SC", "Noto Sans Mono CJK SC")
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	fonts := NewCJK(path)
	if regions, size := fonts.Available(); !slices.Equal(regions, []string{"SC", "JP"}) || size != int64(len(source)) {
		t.Fatalf("Available() = %v, %d", regions, size)
	}
	for _, region := range []string{"SC", "JP"} {
		file, err := fonts.Open(region)
		if err != nil {
			t.Fatal(err)
		}
		whole, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := firstFamily(t, whole); got != familyPrefix+region {
			t.Errorf("first face for %s = %q", region, got)
		}
		// A range that starts inside the replaced offset.
		if _, err := file.Seek(collectionHeader+2, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		part := make([]byte, 5)
		if _, err := io.ReadFull(file, part); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(part, whole[collectionHeader+2:collectionHeader+7]) {
			t.Errorf("range for %s = %x, want %x", region, part, whole[collectionHeader+2:collectionHeader+7])
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fonts.Open("KR"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Open(KR) = %v, want ErrUnavailable", err)
	}
}

func firstFamily(t *testing.T, data []byte) string {
	t.Helper()
	parsed, err := sfnt.ParseCollection(data)
	if err != nil {
		t.Fatal(err)
	}
	font, err := parsed.Font(0)
	if err != nil {
		t.Fatal(err)
	}
	family, err := font.Name(nil, sfnt.NameIDFamily)
	if err != nil {
		t.Fatal(err)
	}
	return family
}

// collection builds an OpenType collection of Go Regular under other names.
func collection(families ...string) []byte {
	out := []byte(collectionTag)
	out = binary.BigEndian.AppendUint32(out, 0x00010000)
	out = binary.BigEndian.AppendUint32(out, uint32(len(families)))
	out = append(out, make([]byte, len(families)*offsetSize)...)
	for i, family := range families {
		binary.BigEndian.PutUint32(out[collectionHeader+i*offsetSize:], uint32(len(out)))
		out = appendRenamed(out, goregular.TTF, family)
	}
	return out
}

// appendRenamed appends font to a collection with its name table replaced.
// Table offsets count from the start of the collection.
func appendRenamed(out, font []byte, family string) []byte {
	units := utf16.Encode([]rune(family))
	name := binary.BigEndian.AppendUint16(nil, 0)
	for _, v := range []uint16{1, 18, 3, 1, 0x409, uint16(sfnt.NameIDFamily), uint16(2 * len(units)), 0} {
		name = binary.BigEndian.AppendUint16(name, v)
	}
	for _, unit := range units {
		name = binary.BigEndian.AppendUint16(name, unit)
	}
	const directory, record = 12, 16
	tables := int(binary.BigEndian.Uint16(font[4:]))
	start := len(out)
	out = append(out, font[:directory+tables*record]...)
	for i := range tables {
		entry := font[directory+i*record:]
		from, length := binary.BigEndian.Uint32(entry[8:]), binary.BigEndian.Uint32(entry[12:])
		body := font[from : from+length]
		if string(entry[:4]) == "name" {
			body = name
		}
		for len(out)%4 != 0 {
			out = append(out, 0)
		}
		at := start + directory + i*record
		binary.BigEndian.PutUint32(out[at+8:], uint32(len(out)))
		binary.BigEndian.PutUint32(out[at+12:], uint32(len(body)))
		out = append(out, body...)
	}
	return out
}
