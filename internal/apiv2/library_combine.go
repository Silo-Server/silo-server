package apiv2

import (
	"context"
	"errors"
	"net/http"

	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarycombine"
	"github.com/Silo-Server/silo-server/internal/models"
)

// LibraryCombineService combines two books libraries
// (*handlers.LibraryCombineHandler).
type LibraryCombineService interface {
	PreviewLibraryCombine(ctx context.Context, targetID, sourceID int) (*librarycombine.Plan, error)
	CombineLibraries(ctx context.Context, targetID, sourceID int, revision string, userID int) (*models.AdminJob, error)
	UnfinishedLibraryCombines(ctx context.Context) ([]librarycombine.Unfinished, error)
}

// LibraryCombining says that a library is being combined with another.
type LibraryCombining struct {
	TargetID    ID   `json:"target_library_id" doc:"The library that stays"`
	SourceID    ID   `json:"source_library_id" doc:"The library that goes"`
	Interrupted bool `json:"interrupted" doc:"The job stopped before it was done. Both libraries wait, unscanned, until previewLibraryCombine and combineLibraries with these two IDs go on"`
}

// markCombining sets Combining on the libraries that a combine has not
// finished with.
func (reg *Registry) markCombining(ctx context.Context, libraries []Library) error {
	if reg.deps.LibraryCombine == nil {
		return nil
	}
	unfinished, err := reg.deps.LibraryCombine.UnfinishedLibraryCombines(ctx)
	if err != nil {
		return serviceProblem(err)
	}
	for _, c := range unfinished {
		combining := &LibraryCombining{TargetID: IDFromInt(int64(c.Target)), SourceID: IDFromInt(int64(c.Source)), Interrupted: c.Interrupted}
		for i := range libraries {
			if libraries[i].ID == combining.TargetID || libraries[i].ID == combining.SourceID {
				libraries[i].Combining = combining
			}
		}
	}
	return nil
}

// LibraryCombineSide is one of the two libraries before the combine.
type LibraryCombineSide struct {
	ID          ID       `json:"id"`
	Name        string   `json:"name" example:"Audiobooks"`
	Paths       []string `json:"paths" doc:"Its folders. The combined library has those of both"`
	BookFormats []string `json:"book_formats" doc:"The formats it shows: audiobook, ebook or both" example:"[\"audiobook\"]"`
	Enabled     bool     `json:"enabled"`
	Books       int      `json:"books" doc:"The books it shows, each counted once however many editions it has" example:"1200"`
	Audiobooks  int      `json:"audiobooks" doc:"The audiobooks it shows" example:"1200"`
	Ebooks      int      `json:"ebooks" doc:"The ebooks it shows" example:"0"`
}

// LibraryCombineConsequence is one thing that changes for people, books, pages
// or settings, or stays although an administrator might expect otherwise.
type LibraryCombineConsequence struct {
	Type     string   `json:"type" doc:"What it is about: accounts_lose_access, groups_lose_access, profiles_lose_access, invitations_lose_access (they can see only one of the two libraries now, and will see neither until an administrator adds the combined one), profiles_hide_library, policies_to_review, books_in_both, books_become_visible, books_become_hidden, books_stay_hidden, home_rows_updated, home_rows_removed, library_rows_moved, library_rows_removed, collections_moved, collections_removed, personal_collections_updated, rules_widened, providers_moved, providers_removed, library_settings_removed, profile_settings_moved or profile_settings_removed. Open vocabulary; docs/libraries-api.md explains each. Show an unknown type by its count" example:"accounts_lose_access"`
	Count    int      `json:"count" doc:"How many accounts, books, rows and so on, always 1 or more" example:"3"`
	Library  string   `json:"library,omitempty" enum:"source,target" doc:"The one of the two libraries that it concerns. For a loss of access, the one they can see now, and for profiles_hide_library the one they hid" example:"source"`
	Format   string   `json:"format,omitempty" doc:"The book format that it concerns: audiobook or ebook" example:"ebook"`
	Reason   string   `json:"reason,omitempty" doc:"Why books become visible or hidden, or stay hidden: format_switched_on (the library hides the format, and the other one shows it) or library_disabled (one of the libraries is switched off). Absent on books_stay_hidden when both libraries hide the format. Open vocabulary" example:"format_switched_on"`
	Settings []string `json:"settings,omitempty" doc:"For library_settings_removed, the settings of the source that differ from the target's: metadata_language, auto_translate_metadata, realtime_monitoring or poster. Open vocabulary" example:"[\"metadata_language\"]"`
}

// LibraryCombinePreview says what combining the two libraries does.
type LibraryCombinePreview struct {
	Target       LibraryCombineSide          `json:"target" doc:"The library that stays, with its ID, name, settings and rows"`
	Source       LibraryCombineSide          `json:"source" doc:"The library that goes once its folders and books are in the other"`
	BookFormats  []string                    `json:"book_formats" doc:"The formats that the combined library shows: those that either of the two shows" example:"[\"audiobook\",\"ebook\"]"`
	Consequences []LibraryCombineConsequence `json:"consequences" doc:"Empty, never null"`
	Revision     string                      `json:"revision" doc:"Names exactly this preview. combineLibraries requires it" example:"9f86d081884c7d659a2feaa0c55ad015"`
	Interrupted  bool                        `json:"interrupted" doc:"These two libraries were being combined and the job stopped. The preview is the one it started with, and combineLibraries goes on from there"`
}

type LibraryCombinePreviewInput struct {
	ID       ID `path:"id" doc:"The library that stays"`
	SourceID ID `query:"source_library_id" required:"true" doc:"The library that goes"`
}
type LibraryCombinePreviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         LibraryCombinePreview
}
type LibraryCombineInput struct {
	ID   ID `path:"id" doc:"The library that stays"`
	Body struct {
		SourceID ID     `json:"source_library_id" doc:"The library that goes"`
		Revision string `json:"revision" minLength:"1" maxLength:"128" doc:"The revision of the preview that the administrator agreed to"`
	}
}

func registerLibraryCombine(reg *Registry) {
	op := func(method, id, summary string) Operation {
		out := Operation{Operation: humaOp(method, Prefix+"/libraries/{id}/combine", id, "libraries", summary),
			Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true}
		out.Errors = []int{http.StatusConflict}
		return out
	}
	Register(reg, op(http.MethodGet, "previewLibraryCombine",
		"Preview combining another books library into this one: what each holds, and everything that changes for people, books, pages and settings. Changes nothing."), reg.previewLibraryCombine)
	start := op(http.MethodPost, "combineLibraries",
		"Queue the job that moves another books library into this one and then deletes that library. No media file is changed or read again. Answers 202 with the job, or 409 when something changed since the preview.")
	start.DefaultStatus, start.RetrySafety = http.StatusAccepted, RetrySafetyDomainIdentity
	Register(reg, start, reg.combineLibraries)
}

func (reg *Registry) previewLibraryCombine(ctx context.Context, in *LibraryCombinePreviewInput) (*LibraryCombinePreviewOutput, error) {
	target, source, p := reg.combinedLibraries(in.ID, in.SourceID, "query.source_library_id")
	if p != nil {
		return nil, p
	}
	plan, err := reg.deps.LibraryCombine.PreviewLibraryCombine(ctx, target, source)
	if err != nil {
		return nil, libraryCombineProblem(err, source, "query.source_library_id")
	}
	out := &LibraryCombinePreviewOutput{CacheControl: cacheControlPrivateNoCache, Body: LibraryCombinePreview{
		Target: libraryCombineSide(plan.Target), Source: libraryCombineSide(plan.Source), BookFormats: append([]string{}, plan.BookFormats...),
		Consequences: make([]LibraryCombineConsequence, 0, len(plan.Consequences)), Revision: plan.Revision, Interrupted: plan.Interrupted,
	}}
	for _, c := range plan.Consequences {
		out.Body.Consequences = append(out.Body.Consequences, LibraryCombineConsequence(c))
	}
	return out, nil
}

func (reg *Registry) combineLibraries(ctx context.Context, in *LibraryCombineInput) (*AdminJobAcceptedOutput, error) {
	target, source, p := reg.combinedLibraries(in.ID, in.Body.SourceID, locationBody+".source_library_id")
	if p != nil {
		return nil, p
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	job, err := reg.deps.LibraryCombine.CombineLibraries(ctx, target, source, in.Body.Revision, userID)
	if err != nil {
		return nil, libraryCombineProblem(err, source, locationBody+".source_library_id")
	}
	return acceptedJob(job), nil
}

func (reg *Registry) combinedLibraries(target, source ID, sourceLocation string) (targetID, sourceID int, p *Problem) {
	if reg.deps.LibraryCombine == nil {
		return 0, 0, unavailable("combining libraries")
	}
	if targetID, p = libraryID(target); p != nil {
		return 0, 0, p
	}
	sourceID, p = source.positive(sourceLocation)
	return targetID, sourceID, p
}

func libraryCombineSide(l librarycombine.Library) LibraryCombineSide {
	return LibraryCombineSide{ID: IDFromInt(int64(l.ID)), Name: l.Name, Paths: append([]string{}, l.Paths...), BookFormats: append([]string{}, l.BookFormats...),
		Enabled: l.Enabled, Books: l.Books, Audiobooks: l.Audiobooks, Ebooks: l.Ebooks}
}

// libraryCombineProblem names the reason of a refusal as the code of its error,
// at the member that names the library it is about.
func libraryCombineProblem(err error, source int, sourceLocation string) error {
	if errors.Is(err, mediacatalog.ErrFolderNotFound) {
		return NewProblem(TypeNotFound, "No library has that identifier.")
	}
	refusal, ok := errors.AsType[*librarycombine.Refusal](err)
	if !ok {
		return serviceProblem(err)
	}
	location := "path.id"
	if refusal.LibraryID == 0 || refusal.LibraryID == source {
		location = sourceLocation
	}
	kind, detail := TypeConflict, ""
	switch refusal.Reason {
	case librarycombine.RefusedSameLibrary:
		kind, detail = TypeValidationFailed, "Choose two different libraries."
	case librarycombine.RefusedNotBooks:
		kind, detail = TypeValidationFailed, "Only books libraries can be combined."
	case librarycombine.RefusedUserStore:
		detail = "This server keeps user data in SQLite files, so libraries cannot be combined."
	case librarycombine.RefusedOverlap:
		detail = "A folder of one library is inside a folder of the other. Change the folders first."
	case librarycombine.RefusedScanning:
		detail = "One of the libraries is being scanned. Try again when the scan is finished."
	case librarycombine.RefusedRefreshing:
		detail = "The metadata of one of the libraries is being refreshed. Try again when that is finished."
	case librarycombine.RefusedDeleting:
		detail = "One of the libraries is being deleted."
	case librarycombine.RefusedCombining:
		detail = "One of the libraries is already being combined."
	case librarycombine.RefusedOutdated:
		detail = "Something changed since the preview. Look at the new preview before you combine the libraries."
	}
	return NewProblem(kind, detail).WithErrors(ProblemError{Location: location, Code: refusal.Reason, Detail: detail})
}
