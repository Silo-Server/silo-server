package handlers

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/blobgc"
)

// tvChannelImageDir matches a channel's uploaded image directory,
// tv-channel-images/{channel id}/, at the start of a key.
var tvChannelImageDir = regexp.MustCompile(`^` + tvChannelImagePrefix + `/([1-9][0-9]*)/`)

// TVChannelImageBlobNamespace describes channels' uploaded logos to blobgc:
// a channel's directory is deleted whole, and is live while the channel's
// row is. A live source's refresh that removes channels
// (livetv.Source.RemoveUnlistedAfterDays) queues the directories of those
// with an uploaded logo in its own transaction, so the collector deletes
// them in its own time, resuming after a failure.
func TVChannelImageBlobNamespace() blobgc.Namespace {
	return blobgc.Namespace{Root: tvChannelImagePrefix + "/", Group: tvChannelImageGroup, Live: liveTVChannelImages}
}

func tvChannelImageGroup(key string) (string, bool) {
	dir := tvChannelImageDir.FindString(key)
	return dir, dir != ""
}

func liveTVChannelImages(ctx context.Context, db blobgc.Querier, prefixes []string) (map[string]bool, error) {
	dirs := map[string]string{}
	ids := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if m := tvChannelImageDir.FindStringSubmatch(prefix); m != nil {
			dirs[m[1]] = prefix
			ids = append(ids, m[1])
		}
	}
	live := map[string]bool{}
	if len(ids) == 0 {
		return live, nil
	}
	rows, err := db.Query(ctx, `SELECT id FROM tv_channels WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range kept {
		live[dirs[id]] = true
	}
	return live, nil
}
