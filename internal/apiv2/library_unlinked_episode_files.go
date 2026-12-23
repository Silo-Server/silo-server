package apiv2

import (
	"context"
	"strconv"
	"strings"
)

// UnlinkedEpisodeFile is a file that belongs to a series but to no episode.
type UnlinkedEpisodeFile struct {
	FileID      ID     `json:"file_id" example:"42"`
	ContentID   string `json:"content_id" doc:"The series the file belongs to" example:"series:lost-2004"`
	Title       string `json:"title" doc:"The series title" example:"Lost"`
	Year        int    `json:"year" doc:"The series year, 0 when unknown" example:"2004"`
	LibraryID   ID     `json:"library_id" example:"2"`
	LibraryName string `json:"library_name" example:"TV"`
	FilePath    string `json:"file_path" example:"/media/tv/Lost (2004)/Season 02/Lost - S02E00.mkv"`
}

// UnlinkedEpisodeFileListInput is the listUnlinkedEpisodeFiles request.
type UnlinkedEpisodeFileListInput struct {
	LimitParam
	Query  string `query:"q" doc:"Substring over series title, file path or library name"`
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
}

// UnlinkedEpisodeFileCollectionOutput is the listUnlinkedEpisodeFiles response.
type UnlinkedEpisodeFileCollectionOutput struct {
	Body UnlinkedEpisodeFileCollection
}

// UnlinkedEpisodeFileCollection is the named envelope the contract carries.
type UnlinkedEpisodeFileCollection struct {
	Collection[UnlinkedEpisodeFile]
	Total int `json:"total" doc:"Unlinked episode files matching the filter across every page" example:"1"`
}

func (reg *Registry) listUnlinkedEpisodeFiles(ctx context.Context, cursors *Cursors, in *UnlinkedEpisodeFileListInput) (*UnlinkedEpisodeFileCollectionOutput, error) {
	svc, p := reg.libraryAdmin()
	if p != nil {
		return nil, p
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	search := strings.TrimSpace(in.Query)
	scope := CursorScope{OperationID: opListUnlinkedEpisodeFiles, Security: strconv.Itoa(userID), Filter: search, Sort: "title", Tiebreaker: "content_id,file_path,file_id"}
	offset, p := decodeOffset(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	views, total, err := svc.ListUnlinkedEpisodeFiles(ctx, search, in.Limit+1, offset)
	if err != nil {
		return nil, libraryProblem(err)
	}
	views, next, p := offsetPage(cursors, scope, len(views), in.Limit, offset, views)
	if p != nil {
		return nil, p
	}
	items := make([]UnlinkedEpisodeFile, 0, len(views))
	for _, v := range views {
		items = append(items, UnlinkedEpisodeFile{
			FileID:      IDFromInt(int64(v.FileID)),
			ContentID:   v.ContentID,
			Title:       v.Title,
			Year:        v.Year,
			LibraryID:   IDFromInt(int64(v.LibraryID)),
			LibraryName: v.LibraryName,
			FilePath:    v.FilePath,
		})
	}
	return &UnlinkedEpisodeFileCollectionOutput{Body: UnlinkedEpisodeFileCollection{Collection: Paginated(items, next), Total: total}}, nil
}
