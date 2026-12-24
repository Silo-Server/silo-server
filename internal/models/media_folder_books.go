package models

import "github.com/Silo-Server/silo-server/internal/librarykind"

// HasAudiobooks reports whether the library is a books library that holds
// audiobooks.
func (f *MediaFolder) HasAudiobooks() bool {
	return f != nil && librarykind.HasAudiobooks(f.Type, f.BookFormats)
}

// HasEbooks reports whether the library is a books library that holds ebooks.
func (f *MediaFolder) HasEbooks() bool {
	return f != nil && librarykind.HasEbooks(f.Type, f.BookFormats)
}
