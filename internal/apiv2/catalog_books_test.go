package apiv2

import "testing"

// Where the files of a book are is for the viewers who see the paths of an
// item's versions, and no one else.
func TestBookFilesHideTheirPath(t *testing.T) {
	detail := fakeBookDetail()
	const path = "/media/books/The Long Road, part 1.m4b"
	detail.Book.Editions[0].Versions[0].FilePath = path
	if file := bookDetailOf(detail).Editions[0].Files[0]; file.FilePath != path {
		t.Fatalf("a curator gets %+v, want the path", file)
	}
	detail.HideFileIdentity()
	if file := bookDetailOf(detail).Editions[0].Files[0]; file.FilePath != "" || file.FileName == "" {
		t.Fatalf("another viewer gets %+v, want the name without the path", file)
	}
}
