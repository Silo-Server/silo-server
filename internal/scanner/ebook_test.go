package scanner

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseEbookOPFSidecarRejectsSymlinkedSidecar(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "outside-library.opf")
	sidecar := `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/">
  <metadata><dc:title>Smuggled</dc:title></metadata>
</package>`
	if err := os.WriteFile(target, []byte(sidecar), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "Dune.opf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := parseEbookOPFSidecar(link); err == nil {
		t.Fatal("parseEbookOPFSidecar accepted a symlinked sidecar; a leaf swapped to a symlink after the Lstat gate would be followed to its target")
	}
}

func TestReadEPUBZipEntryRejectsOversizedEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.epub")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create epub: %v", err)
	}
	zw := zip.NewWriter(file)
	w, err := zw.Create("OPS/content.opf")
	if err != nil {
		t.Fatalf("create zip entry: %v", err)
	}
	if _, err := w.Write([]byte(strings.Repeat("x", maxEPUBMetadataEntrySize+1))); err != nil {
		t.Fatalf("write zip entry: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}

	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer reader.Close()

	_, err = readEPUBZipEntry(&reader.Reader, "OPS/content.opf")
	if err == nil || !strings.Contains(err.Error(), "epub entry too large") {
		t.Fatalf("readEPUBZipEntry error = %v, want size limit error", err)
	}
}

func TestCollectEbookRootScansExcludesUnmountedRootFromReconciliation(t *testing.T) {
	healthy := t.TempDir()
	if err := os.WriteFile(filepath.Join(healthy, "book.epub"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write ebook: %v", err)
	}
	unmounted := filepath.Join(t.TempDir(), "gone")

	scans, err := collectEbookRootScans(t.Context(), 44, []string{unmounted, healthy}, nil)
	if err != nil {
		t.Fatalf("collectEbookRootScans: %v", err)
	}
	if len(scans) != 2 {
		t.Fatalf("scans = %d, want 2", len(scans))
	}
	if !scans[0].failed() || scans[0].rootErr == nil {
		t.Fatalf("unmounted root scan = %+v, want failed with rootErr", scans[0])
	}
	if scans[1].failed() || len(scans[1].files) != 1 {
		t.Fatalf("healthy root scan = %+v, want 1 file and no failure", scans[1])
	}

	reconcileRoots, sawFiles := splitEbookReconcileRoots(scans)
	if !sawFiles {
		t.Fatal("sawFiles = false, want true for the healthy root")
	}
	if len(reconcileRoots) != 1 || reconcileRoots[0] != healthy {
		t.Fatalf("reconcileRoots = %v, want only the healthy root: an unmounted root must never be reconciled (no mass-missing, no deletion)", reconcileRoots)
	}
}

func TestCollectEbookRootScansMidWalkSubtreeErrorExcludesRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permission-based subtree failure cannot be simulated as root")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "readable.epub"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write ebook: %v", err)
	}
	locked := filepath.Join(root, "zz-locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(locked, "hidden.epub"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write hidden ebook: %v", err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	scans, err := collectEbookRootScans(t.Context(), 44, []string{root}, nil)
	if err != nil {
		t.Fatalf("collectEbookRootScans: %v", err)
	}
	if len(scans) != 1 {
		t.Fatalf("scans = %d, want 1", len(scans))
	}
	if len(scans[0].walkFailures) == 0 || !scans[0].failed() {
		t.Fatalf("scan = %+v, want walk failure recorded for unreadable subtree", scans[0])
	}
	if len(scans[0].files) != 1 {
		t.Fatalf("files = %v, want the readable ebook still indexed", scans[0].files)
	}
	// The unseen hidden.epub must not be marked missing: the whole root sits
	// out of reconciliation.
	if roots, _ := splitEbookReconcileRoots(scans); len(roots) != 0 {
		t.Fatalf("reconcileRoots = %v, want none after a mid-walk subtree error", roots)
	}
}

type fakeEbookCleanupGuard struct {
	allowance    bool
	consumeCalls int
	warnings     []string
	consumeErr   error
}

func (f *fakeEbookCleanupGuard) ConsumeEmptyCleanupAllowance(_ context.Context, _ int) (bool, error) {
	f.consumeCalls++
	return f.allowance, f.consumeErr
}

func (f *fakeEbookCleanupGuard) SetScanWarning(_ context.Context, _ int, code, _ string, _ time.Time) error {
	f.warnings = append(f.warnings, code)
	return nil
}

func TestEbookEmptyCleanupAllowedRequiresExplicitAllowance(t *testing.T) {
	guard := &fakeEbookCleanupGuard{allowance: false}

	allowed, err := ebookEmptyCleanupAllowed(context.Background(), guard, 44, true)
	if err != nil {
		t.Fatalf("ebookEmptyCleanupAllowed: %v", err)
	}
	if allowed {
		t.Fatal("allowed = true, want false: an empty root must not reconcile without confirmation")
	}
	if guard.consumeCalls != 1 {
		t.Fatalf("consumeCalls = %d, want 1", guard.consumeCalls)
	}
	if len(guard.warnings) != 1 || guard.warnings[0] != "empty_root" {
		t.Fatalf("warnings = %v, want one empty_root scan warning", guard.warnings)
	}
}

func writeTestEPUB(t *testing.T, identifiers []string) string {
	return writeTestEPUBWithMeta(t, identifiers, "")
}

func writeTestEPUBWithMeta(t *testing.T, identifiers []string, extraMetaXML string) string {
	return writeTestEPUBWithDescriptionAndMeta(t, identifiers, "Back cover copy", extraMetaXML)
}

func writeTestEPUBWithDescriptionAndMeta(t *testing.T, identifiers []string, description string, extraMetaXML string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "book.epub")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create epub: %v", err)
	}
	zw := zip.NewWriter(file)
	add := func(name, body string) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	add("META-INF/container.xml", `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`)
	var identifierXML strings.Builder
	for _, identifier := range identifiers {
		identifierXML.WriteString("    <dc:identifier>")
		identifierXML.WriteString(identifier)
		identifierXML.WriteString("</dc:identifier>\n")
	}
	add("OPS/content.opf", `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
  <metadata>
    <dc:title>The Test Ebook</dc:title>
    <dc:creator>Ada Writer</dc:creator>
    <dc:creator>Ben Author</dc:creator>
`+identifierXML.String()+`
    <dc:publisher>Silo Press</dc:publisher>
    <dc:date>2024-03-10</dc:date>
    <dc:language>en</dc:language>
    <dc:subject>Fiction</dc:subject>
    <dc:subject>Adventure</dc:subject>
    <dc:description>`+description+`</dc:description>
    <meta name="calibre:series" content="Test Series"/>
    <meta name="calibre:series_index" content="2"/>
`+extraMetaXML+`
  </metadata>
</package>`)
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close epub: %v", err)
	}
	return path
}

func writeTestEPUBWithOPFBytes(t *testing.T, opf []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "book.epub")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create epub: %v", err)
	}
	zw := zip.NewWriter(file)
	add := func(name string, body []byte) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	add("META-INF/container.xml", []byte(`<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`))
	add("OPS/content.opf", opf)
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close epub: %v", err)
	}
	return path
}
