package backup

import (
	"bytes"
	"io"
	"log/slog"
	"os"
)

// documentSpool holds a restore set's documents in a temporary file until
// the archive is written: the index comes first in the archive and lists
// every document's digest, so all of them are built before any is written.
// Together the account documents can be far larger than memory, as the read
// side allows for (restoreset_spill.go). The file is unlinked as soon as it
// is open, so a process that stops leaves nothing behind.
//
// A document the file cannot take stays in memory: a full or read-only
// temporary directory must not fail a backup. Nor may the file fill a disk the
// directory shares with the database, so it stops while freeSpaceMargin is
// still free.
type documentSpool struct {
	file *os.File
	size int64
	// failed stops further writes after the first that failed.
	failed bool
}

// add stores a document and returns where it is.
func (s *documentSpool) add(file FileDigest, data []byte) builtDocument {
	doc := builtDocument{file: file, offset: s.size}
	if !s.failed {
		if err := s.write(data); err != nil {
			slog.Warn("a restore set's documents are kept in memory; the temporary directory cannot hold them",
				"component", "backup", "error", err)
			s.failed = true
		}
	}
	if s.failed {
		doc.data = data
	} else {
		s.size += file.Size
	}
	return doc
}

// spoolSpace checks the room for a document. A variable so a test can run out.
var spoolSpace = checkSpillSpace

func (s *documentSpool) write(data []byte) error {
	if err := spoolSpace(os.TempDir(), int64(len(data))); err != nil {
		return err
	}
	if s.file == nil {
		file, err := os.CreateTemp("", "silo-restore-set-")
		if err != nil {
			return err
		}
		if err := os.Remove(file.Name()); err != nil {
			_ = file.Close()
			return err
		}
		s.file = file
	}
	_, err := s.file.WriteAt(data, s.size)
	return err
}

// open reads a stored document.
func (s *documentSpool) open(doc builtDocument) io.Reader {
	if doc.data != nil {
		return bytes.NewReader(doc.data)
	}
	return io.NewSectionReader(s.file, doc.offset, doc.file.Size)
}

func (s *documentSpool) close() {
	if s.file != nil {
		_ = s.file.Close()
	}
}
