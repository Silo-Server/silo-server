package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarycombine"
	"github.com/Silo-Server/silo-server/internal/models"
)

const fakeCombineRevision = "9f86d081884c7d659a2feaa0c55ad015"

// fakeLibraryCombine combines library 3, with ebooks, into library 2, with
// audiobooks. Library 1 holds films, and library 4 is being scanned.
type fakeLibraryCombine struct{}

func (fakeLibraryCombine) PreviewLibraryCombine(_ context.Context, target, source int) (*librarycombine.Plan, error) {
	switch {
	case target == source:
		return nil, &librarycombine.Refusal{Reason: librarycombine.RefusedSameLibrary, LibraryID: source}
	case source == 1:
		return nil, &librarycombine.Refusal{Reason: librarycombine.RefusedNotBooks, LibraryID: source}
	case source == 4:
		return nil, &librarycombine.Refusal{Reason: librarycombine.RefusedScanning, LibraryID: source}
	case target != 2 || source != 3:
		return nil, mediacatalog.ErrFolderNotFound
	}
	return &librarycombine.Plan{
		Target:      librarycombine.Library{ID: 2, Name: "Audiobooks", Paths: []string{"/books/audio"}, BookFormats: []string{"audiobook"}, Enabled: true, Books: 1200, Audiobooks: 1200},
		Source:      librarycombine.Library{ID: 3, Name: "Ebooks", Paths: []string{"/books/text"}, BookFormats: []string{"ebook"}, Enabled: true, Books: 800, Ebooks: 810},
		BookFormats: []string{"audiobook", "ebook"},
		Consequences: []librarycombine.Consequence{
			{Type: librarycombine.AccountsLoseAccess, Library: librarycombine.LibrarySource, Count: 2},
			{Type: librarycombine.BooksInBoth, Count: 300},
			{Type: librarycombine.BooksBecomeVisible, Library: librarycombine.LibraryTarget, Format: "ebook", Reason: librarycombine.ReasonFormatOn, Count: 5},
			{Type: librarycombine.ProvidersMoved, Format: "ebook", Count: 1},
			{Type: librarycombine.LibrarySettingsRemoved, Count: 1, Settings: []string{"metadata_language"}},
			{Type: librarycombine.ProfilesLoseAccess, Library: librarycombine.LibraryTarget, Count: 1},
		},
		Revision: fakeCombineRevision,
	}, nil
}

func (f fakeLibraryCombine) CombineLibraries(ctx context.Context, target, source int, revision string, _ int) (*models.AdminJob, error) {
	if _, err := f.PreviewLibraryCombine(ctx, target, source); err != nil {
		return nil, err
	}
	if revision != fakeCombineRevision {
		return nil, &librarycombine.Refusal{Reason: librarycombine.RefusedOutdated}
	}
	return &models.AdminJob{ID: "01J00000000000000000000009", JobType: adminjob.JobTypeCombineLibraries, Status: adminjob.StatusQueued, RequestedAt: fixedTime()}, nil
}

func (fakeLibraryCombine) UnfinishedLibraryCombines(context.Context) ([]librarycombine.Unfinished, error) {
	return []librarycombine.Unfinished{{Target: 2, Source: 3, Interrupted: true}}, nil
}

func libraryCombineFixtureCases() []fixtureCase {
	const path, problem = Prefix + "/libraries/2/combine", "#/components/schemas/Problem"
	content := []string{"Content-Type"}
	admin := bearer(adminToken)
	return []fixtureCase{
		{name: "library_combine_preview", operationID: "previewLibraryCombine", method: "GET", path: path + "?source_library_id=3", headers: admin, status: 200, assertHeaders: append([]string{"Cache-Control"}, content...), schema: "#/components/schemas/LibraryCombinePreview", scenario: "What combining a library of ebooks into one of audiobooks changes, as typed consequences."},
		{name: "library_combine_preview_not_books", operationID: "previewLibraryCombine", method: "GET", path: path + "?source_library_id=1", headers: admin, status: 422, assertHeaders: content, schema: problem, scenario: "Only books libraries can be combined."},
		{name: "library_combine_preview_scanning", operationID: "previewLibraryCombine", method: "GET", path: path + "?source_library_id=4", headers: admin, status: 409, assertHeaders: content, schema: problem, scenario: "A library that is being scanned cannot be combined now. The code of the error is the reason."},
		{name: "library_combine_accepted", operationID: "combineLibraries", method: "POST", path: path, headers: admin, body: `{"source_library_id":"3","revision":"` + fakeCombineRevision + `"}`, status: 202, assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, schema: adminJobSchemaRef, scenario: "Combining is queued as a library job."},
		{name: "library_combine_outdated", operationID: "combineLibraries", method: "POST", path: path, headers: admin, body: `{"source_library_id":"3","revision":"another"}`, status: 409, assertHeaders: content, schema: problem, scenario: "Something changed since the preview, so the administrator has to look again."},
	}
}
