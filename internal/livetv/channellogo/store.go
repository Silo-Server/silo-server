package channellogo

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The columns the two addresses are stored in, encrypted, each bound to its
// row: a playlist entry's logo beside the channel's stream address
// (sourcestore), a guide channel's icon with the channels its document lists
// (epg). These names are those stores' own; a change there is a change here.
const (
	logoTable  = "tv_channel_locators"
	logoColumn = "logo_ciphertext"
	iconTable  = "tv_epg_source_channels"
	iconColumn = "icon_ciphertext"
)

// Store reads the logo addresses of live channels from the database. It only
// reads, and only the channels it is asked about.
type Store struct {
	db     *pgxpool.Pool
	cipher *secret.Cipher
}

func NewStore(db *pgxpool.Pool, cipher *secret.Cipher) *Store {
	return &Store{db: db, cipher: cipher}
}

// Candidates answers each channel's logo addresses in the order they are
// tried: the playlist entry's logo, then the mapped guide channel's icon.
// Only the channels a viewer's lineup has (turned on, still listed, of a
// source that is turned on, as tv.Repository decides) and without an
// uploaded logo are answered, and a guide icon only from a guide source that
// is turned on and a guide channel the channel is matched to (shared_id,
// which names one it is not matched to, has none); a channel with neither address has no entry. An address that does not
// decrypt is left out without a word: its row is not this read's to judge.
func (s *Store) Candidates(ctx context.Context, channelIDs []string) (map[string][]Candidate, error) {
	return s.candidates(ctx, channelIDs, false)
}

// candidates is Candidates, or AdminCandidates for admin.
func (s *Store) candidates(ctx context.Context, channelIDs []string, admin bool) (map[string][]Candidate, error) {
	out := map[string][]Candidate{}
	if len(channelIDs) == 0 {
		return out, nil
	}
	// A channel with an uploaded logo shows viewers that one: none of its
	// source's. A source's stamp is its config generation and the time of its
	// last refresh, so a failure held against it ends when either changes.
	// Each icon belongs to the configuration that committed the channel
	// list, even when the subsequent schedule publication was interrupted.
	rows, err := s.db.Query(ctx, `
		SELECT c.id, c.source_id, COALESCE(l.logo_ciphertext, ''), NOT src.enabled,
			src.config_generation || '/' || COALESCE(extract(epoch FROM src.last_refresh_at)::bigint, 0),
			COALESCE(c.guide_source_id, ''), c.guide_channel_key, COALESCE(e.icon_ciphertext, ''), COALESCE(NOT g.enabled, false),
			COALESCE(g.channels_config_generation || '/' || COALESCE(extract(epoch FROM g.last_refresh_at)::bigint, 0), '')
		FROM tv_channels c
		JOIN tv_sources src ON src.id = c.source_id
		LEFT JOIN tv_channel_locators l ON l.channel_id = c.id AND l.config_generation = src.config_generation
		LEFT JOIN tv_epg_sources g ON g.id = c.guide_source_id AND (g.enabled OR $3) AND c.guide_match IN ('override', 'guide_id', 'name')
		LEFT JOIN tv_epg_source_channels e ON e.epg_source_id = g.id AND e.channel_key = c.guide_channel_key
		WHERE c.id = ANY($1) AND c.source_id <> $2
		  AND ($3 OR (c.enabled AND c.present AND src.enabled AND c.artwork_ref = ''))`, channelIDs, tv.ScheduledSourceID, admin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sourceID, logo, sourceStamp, guideID, guideKey, icon, guideStamp string
		var sourceOff, guideOff bool
		if err := rows.Scan(&id, &sourceID, &logo, &sourceOff, &sourceStamp, &guideID, &guideKey, &icon, &guideOff, &guideStamp); err != nil {
			return nil, err
		}
		var list []Candidate
		if address := s.open(logo, secret.RowAAD(logoTable, logoColumn, id)); address != "" {
			list = append(list, Candidate{Address: livetv.NewSecret(address), Origin: OriginPlaylist, SourceID: sourceID, Stamp: sourceStamp,
				SourceOff: sourceOff})
		}
		if guideID != "" && guideStamp != "" {
			if address := s.open(icon, secret.RowAAD(iconTable, iconColumn, guideID+"/"+guideKey)); address != "" {
				list = append(list, Candidate{Address: livetv.NewSecret(address), Origin: OriginGuide, SourceID: guideID, Stamp: guideStamp,
					SourceOff: guideOff})
			}
		}
		if len(list) > 0 {
			out[id] = list
		}
	}
	return out, rows.Err()
}

// AdminCandidates answers the logo addresses an administrator's read of
// live channels shows, as Candidates orders them, for every live channel
// asked about: also one with an uploaded logo, one turned off, one its
// source no longer lists, and one of a source that is off. An address of a
// source, or guide source, that is off is marked SourceOff: never fetched.
// A guide icon comes from a guide channel the channel is matched to, as
// for viewers. A scheduled channel has no entry.
func (s *Store) AdminCandidates(ctx context.Context, channelIDs []string) (map[string][]Candidate, error) {
	return s.candidates(ctx, channelIDs, true)
}

func (s *Store) open(ciphertext, aad string) string {
	if ciphertext == "" || s.cipher == nil {
		return ""
	}
	plain, err := s.cipher.Decrypt(ciphertext, aad)
	if err != nil {
		return ""
	}
	return plain
}

// SourceRequests answers how to reach a candidate's address from the
// configs of the live core's source and guide stores, read when a fetch
// starts: errSourceOff, and no config, for a source or guide source that is
// off as that read finds it.
type SourceRequests struct {
	Sources func() livetv.SourceStore
	Guides  func() livetv.GuideStore
}

var errNoStore = errors.New("channel logo: the source's store is not in this build")

func (r SourceRequests) Request(ctx context.Context, c Candidate) (Request, error) {
	switch c.Origin {
	case OriginPlaylist:
		var store livetv.SourceStore
		if r.Sources != nil {
			store = r.Sources()
		}
		if store == nil {
			return Request{}, errNoStore
		}
		// Read afresh, whatever a view of the channel said: a source turned
		// off is never asked.
		config, generation, err := store.EnabledConfig(ctx, c.SourceID)
		if err := checkCandidate(c, generation, err); err != nil {
			return Request{}, err
		}
		switch {
		case config.Playlist != nil:
			base := parse(config.Playlist.Location.URL)
			return Request{Policy: livetv.AddressPolicy{AllowPrivate: config.Playlist.AllowPrivate}.ForSource(base),
				Origin: base, Headers: config.Playlist.Headers}, nil
		case config.Tuner != nil:
			base := parse(config.Tuner.BaseURL)
			if base == nil {
				return Request{}, livetv.ErrBlockedAddress
			}
			return Request{Policy: livetv.AddressPolicy{AllowPrivate: true, DeviceHost: base.Hostname()}.ForSource(base), Origin: base}, nil
		}
		return Request{}, livetv.ErrInvalid
	case OriginGuide:
		var store livetv.GuideStore
		if r.Guides != nil {
			store = r.Guides()
		}
		if store == nil {
			return Request{}, errNoStore
		}
		config, generation, err := store.EnabledConfig(ctx, c.SourceID)
		if err := checkCandidate(c, generation, err); err != nil {
			return Request{}, err
		}
		base := parse(config.Location.URL)
		return Request{Policy: livetv.AddressPolicy{AllowPrivate: config.AllowPrivate}.ForSource(base),
			Origin: base, Headers: config.Headers}, nil
	}
	return Request{}, livetv.ErrInvalid
}

func checkCandidate(c Candidate, generation int64, err error) error {
	switch {
	case errors.Is(err, livetv.ErrNotAvailable):
		return errSourceOff
	case err != nil:
		return err
	case c.Stamp != "" && !strings.HasPrefix(c.Stamp, strconv.FormatInt(generation, 10)+"/"):
		// A queued address from before an edit cannot use the new headers.
		return errSourceOff
	}
	return nil
}

// parse is a source's own address, or nil when it has none (a document read
// from the import directory) or it does not parse.
func parse(address livetv.Secret) *url.URL {
	if address.IsZero() {
		return nil
	}
	u, err := url.Parse(address.Reveal())
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

// Warming's keys: a source's channels, and the channels mapped to a guide
// source.
const (
	warmSourcePrefix = "source:"
	warmGuidePrefix  = "guide:"
)

// WarmStamps answers a stamp for each source and guide source that is
// turned on (WarmReader). A source's changes with its config generation,
// its last refresh and the last edit of any of its channels: turning
// channels on, or mapping them to a guide channel, warms them. A guide
// source's changes with its config generation and its last refresh. It
// reads every channel's edit time, one pass over the channels a minute.
func (s *Store) WarmStamps(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT $2 || src.id, src.config_generation || '/' || COALESCE(src.last_refresh_at::text, '') || '/' || COALESCE(c.edited::text, '')
		FROM tv_sources src
		LEFT JOIN (SELECT source_id, max(updated_at) AS edited FROM tv_channels GROUP BY source_id) c ON c.source_id = src.id
		WHERE src.enabled AND src.id <> $1
		UNION ALL
		SELECT $3 || g.id, g.config_generation || '/' || COALESCE(g.last_refresh_at::text, '')
		FROM tv_epg_sources g
		WHERE g.enabled`, tv.ScheduledSourceID, warmSourcePrefix, warmGuidePrefix)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for rows.Next() {
		var key, stamp string
		if err := rows.Scan(&key, &stamp); err != nil {
			rows.Close()
			return nil, err
		}
		out[key] = stamp
	}
	return out, rows.Err()
}

// WarmChannels answers the channels of a key (WarmReader) whose logo a
// viewer can be shown, as Candidates reads them, by number as numbers and
// then as text: about the order a guide lists them, so the first screens
// are warmed first.
func (s *Store) WarmChannels(ctx context.Context, key string) ([]string, error) {
	var column, id string
	if sourceID, ok := strings.CutPrefix(key, warmSourcePrefix); ok {
		column, id = "c.source_id", sourceID
	} else if guideID, ok := strings.CutPrefix(key, warmGuidePrefix); ok {
		column, id = "c.guide_source_id", guideID
	} else {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT c.id
		FROM tv_channels c
		JOIN tv_sources src ON src.id = c.source_id
		WHERE `+column+` = $1 AND c.source_id <> $2 AND c.enabled AND c.present AND src.enabled AND c.artwork_ref = ''
		ORDER BY c.number = '', length(substring(c.number FROM '^[0-9]*')), c.number, c.created_at, c.id`, id, tv.ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
