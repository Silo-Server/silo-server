package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEbookISBNMoveDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, scenario := range []string{"same size", "different size", "another copy still present"} {
		t.Run(scenario, func(t *testing.T) {
			c := newHeldEbookCaseWithData(t, pool, filepath.Join("Before", "book.epub"), isbnEbookBytes(t, "Held Book"))
			contentID, fileID := c.seedReaderState(t)
			root := c.folder.Paths[0]
			if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND content_group_key = $2`, fileID, "ebook:isbn:"+testEbookISBN); n != 1 {
				t.Fatal("source was not indexed on the ISBN route")
			}
			if scenario == "another copy still present" {
				copyPath := filepath.Join(root, "Copy.epub")
				if err := writeBookFile(copyPath, c.data); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, copyPath)
				copyID := c.contentIDAt(t, copyPath)
				if copyID == contentID {
					t.Fatal("copy should have its own item")
				}
				defer func() {
					if c.contentIDAt(t, copyPath) != copyID {
						t.Error("the other copy changed items")
					}
				}()
			}
			newPath := filepath.Join(root, "Moved.epub")
			if scenario == "different size" {
				replacement := isbnEbookBytes(t, "A Different Volume In The Boxed Set")
				if len(replacement) == len(c.data) {
					t.Fatal("replacement unexpectedly has the same size")
				}
				if err := os.Remove(c.book); err != nil {
					t.Fatal(err)
				}
				if err := writeBookFile(newPath, replacement); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, newPath)
				c.requireSeparate(t, newPath, contentID, fileID)
				return
			}
			if err := os.Rename(c.book, newPath); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, newPath)
			if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND content_id = $2
				AND file_path = $3 AND missing_since IS NULL`, fileID, contentID, newPath); n != 1 {
				t.Fatal("the original file row and item did not move")
			}
			if n := c.readerStateRows(t, contentID, fileID); n != 3 {
				t.Fatalf("reader state rows = %d, want 3", n)
			}
		})
	}
}

func TestEbookMoveLeavesFilesUnderEmptyNestedMountDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, order := range []string{"rows present", "rows already missing"} {
		t.Run(order, func(t *testing.T) {
			c := newHeldEbookCase(t, pool, filepath.Join("nas", "Author", "book.epub"))
			contentID, fileID := c.seedReaderState(t)
			root := c.folder.Paths[0]
			mount := filepath.Join(root, "nas")
			otherOldPath := filepath.Join(mount, "Another", "Other.epub")
			if err := writeBookFile(otherOldPath, testEbookBytes(t, "Another Book", "Another Author")); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, otherOldPath)
			if err := os.Rename(mount, filepath.Join(t.TempDir(), "offline")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(mount, 0o755); err != nil {
				t.Fatal(err)
			}
			mountTime := time.Now().Add(-time.Hour)
			if err := os.Chtimes(mount, mountTime, mountTime); err != nil {
				t.Fatal(err)
			}
			markedMissing := order == "rows already missing"
			if markedMissing {
				c.scan(t)
			}
			newPath := filepath.Join(root, "Incoming.epub")
			if err := writeBookFile(newPath, c.data); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, newPath)
			c.requireSeparate(t, newPath, contentID, fileID)
			if n := c.count(t, `SELECT count(*) FROM media_files
				WHERE file_path IN ($1, $2) AND (missing_since IS NOT NULL) = $3`,
				c.book, otherOldPath, markedMissing); n != 2 {
				t.Fatalf("cataloged files with expected missing state = %d, want 2", n)
			}
		})
	}
}
