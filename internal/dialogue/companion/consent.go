package companion

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The reasons a send stops. The first four are the admin's consent changing
// or a source going away; the claim loss is another run having taken the
// recap over. None of them is a provider failure, so none starts a cooldown.
var (
	// ErrLibraryOff means the server's Watch Companion setting is off, or the
	// playing file's library is disabled or no longer opted in.
	ErrLibraryOff = errors.New("the Watch Companion is off for the server or the library")
	// ErrNoProvider means no AI text provider is configured.
	ErrNoProvider = errors.New("no AI text provider is configured")
	// ErrProviderChanged means the admin changed where text goes (the provider,
	// its endpoint, model, auth mode or service tier) after the run chose its
	// destination. The run stops before sending; the next request starts over
	// with the new provider.
	ErrProviderChanged = errors.New("the AI text provider changed during the run")
	// ErrSourceGone means a file the recap reads is missing, rejected by the
	// probe or no longer in the playing file's library.
	ErrSourceGone = errors.New("a source file is missing, rejected or in another library")
	// ErrClaimLost means another run took the recap over.
	ErrClaimLost = errors.New("this run no longer holds the recap's claim")
)

// stoppedByConsent reports whether err ends a recap without blaming the
// provider: the run releases its claim and the next request starts over.
func stoppedByConsent(err error) bool {
	return errors.Is(err, ErrLibraryOff) || errors.Is(err, ErrNoProvider) || errors.Is(err, ErrProviderChanged) || errors.Is(err, ErrSourceGone) || errors.Is(err, ErrClaimLost)
}

// sameDestination reports whether a request pinned to pinned still goes where
// the admin's live settings send text. Rotating credentials and the reasoning
// effort are not part of the destination.
func sameDestination(pinned, live llm.Config) bool {
	return pinned.ProviderID == live.ProviderID &&
		pinned.AuthMode == live.AuthMode &&
		pinned.BaseURL == live.BaseURL &&
		pinned.ChatModel == live.ChatModel &&
		pinned.ServiceTier == live.ServiceTier
}

// Libraries reads a library; *catalog.FolderRepository is one.
type Libraries interface {
	GetByID(ctx context.Context, id int) (*models.MediaFolder, error)
}

// FileLookup reads media files by ID; *scanner.FileRepository is one.
type FileLookup interface {
	GetByIDs(ctx context.Context, ids []int) ([]*models.MediaFile, error)
}

// Consent reads, live, what must still hold at every send.
type Consent struct {
	// Enabled reads the server's Watch Companion setting as it is stored, so a
	// send after a save sees it. Required.
	Enabled   func(ctx context.Context) (bool, error)
	Libraries Libraries
	Files     FileLookup
}

// Check reports why the recap of plan may not send subtitle text now, nil when
// it may: the server's setting is on, the playing file's library is enabled and opted in, and every file
// the plan reads still exists, is not rejected and is still in that library.
// Whether a provider is configured is the caller's to ask, since the provider
// lives in the AI client.
func (c Consent) Check(ctx context.Context, plan RecapPlan) error {
	ids := make([]int, len(plan.sources))
	for i, s := range plan.sources {
		ids[i] = s.File.ID
	}
	return c.checkFiles(ctx, plan.library, ids)
}

// checkFiles is Check for a run that reads the files of ids from library.
func (c Consent) checkFiles(ctx context.Context, library int, ids []int) error {
	on, err := c.Enabled(ctx)
	if err != nil {
		return fmt.Errorf("read the Watch Companion setting: %w", err)
	}
	if !on {
		return ErrLibraryOff
	}
	lib, err := c.Libraries.GetByID(ctx, library)
	if err != nil {
		return fmt.Errorf("read library %d: %w", library, err)
	}
	if lib == nil || !lib.Enabled || !lib.DialogueProcessingEnabled {
		return ErrLibraryOff
	}
	files, err := c.Files.GetByIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("read source files: %w", err)
	}
	for _, id := range ids {
		i := slices.IndexFunc(files, func(f *models.MediaFile) bool { return f != nil && f.ID == id })
		if i < 0 {
			return ErrSourceGone
		}
		if f := files[i]; f.MissingSince != nil || f.ProbeRejected() || f.MediaFolderID != library {
			return ErrSourceGone
		}
	}
	return nil
}

// LibraryOpen reports whether the server's setting is on and the library is
// enabled and opted in.
func (c Consent) LibraryOpen(ctx context.Context, library int) (bool, error) {
	on, err := c.Enabled(ctx)
	if err != nil {
		return false, fmt.Errorf("read the Watch Companion setting: %w", err)
	}
	if !on {
		return false, nil
	}
	lib, err := c.Libraries.GetByID(ctx, library)
	if err != nil {
		return false, fmt.Errorf("read library %d: %w", library, err)
	}
	return lib != nil && lib.Enabled && lib.DialogueProcessingEnabled, nil
}
