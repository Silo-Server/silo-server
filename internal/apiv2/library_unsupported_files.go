package apiv2

import (
	"context"
	"strconv"
	"strings"
)

// UnsupportedFile is a video file that library scans leave out because of its
// type, or the parts of one disc in a folder.
type UnsupportedFile struct {
	LibraryID   ID      `json:"library_id" example:"1"`
	LibraryName string  `json:"library_name" example:"Movies"`
	FilePath    string  `json:"file_path" doc:"The file, or the first file of a disc folder. Unique within the library" example:"/media/movies/Copper Lantern (1998)/VIDEO_TS/VIDEO_TS.VOB"`
	FolderPath  string  `json:"folder_path" doc:"The folder that holds the file. Several entries can share it" example:"/media/movies/Copper Lantern (1998)/VIDEO_TS"`
	Reason      string  `json:"reason" doc:"Why scans leave it out: dvd_vob, disc_image, realmedia or disc_stream (a Blu-ray or AVCHD disc folder). More reasons may be added" example:"dvd_vob"`
	FileCount   int     `json:"file_count" doc:"How many files the entry stands for. DVD VOB files and Blu-ray or AVCHD streams share one entry per folder; any other file has its own" example:"5"`
	FirstSeenAt Instant `json:"first_seen_at" example:"2026-01-02T03:04:05.678Z"`
	LastSeenAt  Instant `json:"last_seen_at" example:"2026-01-02T03:04:05.678Z"`
}

// UnsupportedFileListInput is the listUnsupportedFiles request.
type UnsupportedFileListInput struct {
	LimitParam
	Query  string `query:"q" doc:"Substring over file path, library name or reason"`
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
}

// UnsupportedFileCollectionOutput is the listUnsupportedFiles response.
type UnsupportedFileCollectionOutput struct {
	Body UnsupportedFileCollection
}

// UnsupportedFileCollection is the named envelope the contract carries.
type UnsupportedFileCollection struct {
	Collection[UnsupportedFile]
	Total int `json:"total" doc:"Entries matching the filter across every page" example:"1"`
}

func (reg *Registry) listUnsupportedFiles(ctx context.Context, cursors *Cursors, in *UnsupportedFileListInput) (*UnsupportedFileCollectionOutput, error) {
	svc, p := reg.libraryAdmin()
	if p != nil {
		return nil, p
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	search := strings.TrimSpace(in.Query)
	scope := CursorScope{OperationID: opListUnsupportedFiles, Security: strconv.Itoa(userID), Filter: search, Sort: "last_seen_at", Tiebreaker: "library_id,file_path"}
	offset, p := decodeOffset(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	views, total, err := svc.ListUnsupportedFiles(ctx, search, in.Limit+1, offset)
	if err != nil {
		return nil, libraryProblem(err)
	}
	views, next, p := offsetPage(cursors, scope, len(views), in.Limit, offset, views)
	if p != nil {
		return nil, p
	}
	items := make([]UnsupportedFile, 0, len(views))
	for _, v := range views {
		items = append(items, UnsupportedFile{
			LibraryID:   IDFromInt(int64(v.LibraryID)),
			LibraryName: v.LibraryName,
			FilePath:    v.FilePath,
			FolderPath:  v.FolderPath,
			Reason:      v.Reason,
			FileCount:   v.FileCount,
			FirstSeenAt: NewInstant(v.FirstSeenAt),
			LastSeenAt:  NewInstant(v.LastSeenAt),
		})
	}
	return &UnsupportedFileCollectionOutput{Body: UnsupportedFileCollection{Collection: Paginated(items, next), Total: total}}, nil
}
