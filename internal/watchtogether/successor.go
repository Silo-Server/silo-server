package watchtogether

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type historyScopeResolver interface {
	Resolve(context.Context, access.ResolveInput) (access.Scope, error)
}

// SetHistoryScopeResolver enables server-driven room continuation. Unlike a
// manual selection, a natural end happens without a viewer request context.
func (s *Service) SetHistoryScopeResolver(scopes historyScopeResolver) {
	s.historyScopes = scopes
}

// nextEpisode runs before taking the room lock. Check every participant's
// current restrictions against the *same* source. A failed check must never
// silently advance just part of the room or disclose a restricted successor.
func (s *Service) nextEpisode(ctx context.Context, room Room, members []MemberSummary) (*ResolvedSelection, *CreateSuggestionInput, error) {
	repo, ok := s.repo.(*Repository)
	if !ok || s.historyScopes == nil || room.SelectedContentID == nil || room.SelectedFileID == nil || s.files == nil {
		return nil, nil, nil
	}
	resolver, ok := s.selectionResolver.(*CatalogSelectionResolver)
	if !ok {
		return nil, nil, nil
	}
	file, err := s.files.GetByID(ctx, *room.SelectedFileID)
	if err != nil || file == nil {
		return nil, nil, err
	}
	nextID := *room.SelectedContentID
	moreParts := file.PresentationPartTotal > max(1, file.PresentationPartIndex)
	if !moreParts {
		ids, err := catalog.NewEpisodeRepository(repo.pool).SuccessorsAfterFiles(ctx, map[string]int{nextID: file.ID}, catalog.AccessFilter{})
		if err != nil || ids[nextID] == "" {
			return nil, nil, err
		}
		nextID = ids[nextID]
	}
	input := SelectItemInput{ContentID: nextID, LibraryID: room.SelectedLibraryID}
	var common map[int]catalog.FileVersion
	var suggestion *CreateSuggestionInput
	for i, member := range roomViewers(room, members) {
		detail, err := s.viewerDetail(ctx, resolver, member, input)
		if err != nil || detail == nil || detail.ContentID != nextID || len(detail.Versions) == 0 {
			return nil, nil, err
		}
		if i == 0 {
			common = successorSources(file, detail, moreParts)
			if !moreParts && room.SelectionMode == RoomSelectionModeVote && detail.Type == suggestionEpisodeType {
				suggestion = successorBallot(detail)
			}
		} else {
			readable := make(map[int]bool, len(detail.Versions))
			for _, v := range detail.Versions {
				readable[v.FileID] = !v.Unreadable
			}
			maps.DeleteFunc(common, func(id int, _ catalog.FileVersion) bool { return !readable[id] })
		}
		if len(common) == 0 {
			return nil, nil, nil
		}
	}
	var selected catalog.FileVersion
	for _, v := range common {
		if selected.FileID == 0 || roomVersionBetter(v, selected) {
			selected = v
		}
	}
	return &ResolvedSelection{ContentID: nextID, FileID: &selected.FileID, LibraryID: input.LibraryID}, suggestion, nil
}

func roomViewers(room Room, members []MemberSummary) []MemberSummary {
	viewers := []MemberSummary{{UserID: room.HostUserID, ProfileID: room.HostProfileID}}
	for _, member := range members {
		if member.UserID != room.HostUserID || member.ProfileID != room.HostProfileID {
			viewers = append(viewers, member)
		}
	}
	return viewers
}

// Existing connections already proved profile membership. Refresh library
// and rating policy for each participant before selecting a common file.
func (s *Service) viewerDetail(ctx context.Context, resolver *CatalogSelectionResolver, member MemberSummary, input SelectItemInput) (*catalog.WatchDetail, error) {
	scope, err := s.historyScopes.Resolve(ctx, access.ResolveInput{UserID: member.UserID, ProfileID: member.ProfileID, SkipPINVerification: true})
	if err != nil {
		return nil, err
	}
	return resolver.watchDetail(access.SetScope(ctx, scope), member.UserID, member.ProfileID, input)
}

// Keep the canonical edition and part fixed. The host may have a higher
// quality ceiling than a guest, so defer choosing the best file until each
// viewer has filtered these interchangeable versions.
func successorSources(current *models.MediaFile, detail *catalog.WatchDetail, moreParts bool) map[int]catalog.FileVersion {
	source := preferredRoomVersion(detail)
	if moreParts {
		source = catalog.FileVersion{
			EditionKey: current.EditionKey, PresentationGroupKey: current.PresentationGroupKey,
			PresentationKind: current.PresentationKind, PresentationPartTotal: current.PresentationPartTotal,
			PresentationPartIndex: max(1, current.PresentationPartIndex) + 1,
		}
	} else if source.PresentationPartIndex > 1 {
		return nil
	}
	files := make(map[int]catalog.FileVersion)
	for _, v := range detail.Versions {
		if v.FileID <= 0 || v.FileID == current.ID || v.Unreadable ||
			v.PresentationGroupKey != source.PresentationGroupKey || v.EditionKey != source.EditionKey ||
			v.PresentationKind != source.PresentationKind || v.PresentationPartIndex != source.PresentationPartIndex ||
			v.PresentationPartTotal != source.PresentationPartTotal {
			continue
		}
		files[v.FileID] = v
	}
	return files
}

// Avoid spoilers in the ballot by using just the series title and number.
func successorBallot(detail *catalog.WatchDetail) *CreateSuggestionInput {
	subtitle := fmt.Sprintf("S%d · E%d", detail.SeasonNumber, detail.EpisodeNumber)
	if detail.EpisodeLabels == models.EpisodeLabelsAirDate && detail.AirDate != "" {
		subtitle = detail.AirDate
	}
	return &CreateSuggestionInput{ContentID: detail.ContentID, ContentType: detail.Type, Title: detail.SeriesTitle, Subtitle: subtitle}
}

// suggestSuccessor runs under the same room row lock as other suggestion
// writers. Keep votes and existing suggestions, including an earlier pick of
// this episode. A full ballot does not prevent the room returning to the lobby.
func (s *Service) suggestSuccessor(ctx context.Context, room Room, input *CreateSuggestionInput) error {
	op := operationFrom(ctx)
	if op == nil || s.suggestions == nil || input == nil || input.Title == "" {
		return nil
	}
	tag, err := op.tx.Exec(ctx, `
		INSERT INTO watch_together_suggestions
			(id,room_id,suggester_user_id,suggester_profile_id,content_id,content_type,title,subtitle,poster_url,note,vote_count,created_at)
		SELECT $1,$2,$3,$4,$5,'episode',$6,$7,'','',0,$8
		WHERE NOT EXISTS(SELECT 1 FROM watch_together_suggestions WHERE room_id=$2 AND content_id=$5)
		  AND (SELECT count(*) FROM watch_together_suggestions WHERE room_id=$2)<$9`,
		uuid.NewString(), room.ID, room.HostUserID, room.HostProfileID, input.ContentID, input.Title, input.Subtitle, s.now(), maxRoomSuggestions)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	afterRoomCommit(ctx, func() {
		s.publishSuggestionUpdate(room.ID)
		lookup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		rows, err := s.suggestions.ListSuggestions(lookup, room.ID, 0, "")
		if err != nil {
			return
		}
		s.mu.Lock()
		dispatches := s.prepareSuggestionDispatchesLocked(s.rooms[room.ID], rows)
		s.mu.Unlock()
		s.runDispatches(dispatches)
	})
	return nil
}
