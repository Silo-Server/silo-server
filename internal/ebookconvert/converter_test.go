package ebookconvert

import (
	"archive/zip"
	"context"
	"io"
	"strings"
	"testing"
)

func newTestConverter(t *testing.T) *Converter {
	t.Helper()
	c, err := NewConverter(context.Background(), Options{})
	if err != nil {
		t.Fatalf("NewConverter: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func assertValidEpub(t *testing.T, path string) {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open epub: %v", err)
	}
	defer zr.Close()
	if len(zr.File) == 0 || zr.File[0].Name != "mimetype" {
		t.Fatalf("first entry not mimetype")
	}
	rc, _ := zr.File[0].Open()
	mt, _ := io.ReadAll(rc)
	rc.Close()
	if strings.TrimSpace(string(mt)) != "application/epub+zip" {
		t.Fatalf("bad mimetype %q", mt)
	}
	var hasContainer, hasContent bool
	for _, fl := range zr.File {
		if fl.Name == "META-INF/container.xml" {
			hasContainer = true
		}
		if strings.HasPrefix(fl.Name, "OEBPS/") {
			hasContent = true
		}
	}
	if !hasContainer {
		t.Fatal("missing META-INF/container.xml")
	}
	if !hasContent {
		t.Fatal("no OEBPS content")
	}
}
