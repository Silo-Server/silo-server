package channellogo

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Program images' addresses are encrypted in their program's row, under its
// id (epg.Publisher).
const (
	programTable        = "tv_epg_programs"
	programIconColumn   = "icon_ciphertext"
	programImagesColumn = "images_ciphertext"
)

// posterSuffix ends the id a program's poster is asked for by. A program's
// own id names its wide image.
const posterSuffix = ".poster"

// PosterID is the id of a program's poster, to this package's service of
// ProgramImageKind.
func PosterID(programID string) string { return programID + posterSuffix }

// ProgramStore reads the image addresses guides name for programs: the
// candidates of a service of ProgramImageKind, by program id. It only
// reads, and only the programs it is asked about.
type ProgramStore struct {
	db     *pgxpool.Pool
	cipher *secret.Cipher
}

func NewProgramStore(db *pgxpool.Pool, cipher *secret.Cipher) *ProgramStore {
	return &ProgramStore{db: db, cipher: cipher}
}

// Candidates answers each program's image addresses, best first, with the
// guide source that named them: for a program's id its still, its backdrop
// and the icon its guide gives without saying what it shows, and for its
// PosterID its poster. Only the programs a viewer's guide shows are answered: a
// guide's program on a live channel that is turned on, still listed, of a
// source that is turned on, from a guide source that is turned on. An
// address that does not decrypt is left out without a word. A retained
// program belongs to the generation that supplied it, even after the
// guide publishes another generation.
func (s *ProgramStore) Candidates(ctx context.Context, programIDs []string) (map[string][]Candidate, error) {
	out := map[string][]Candidate{}
	if len(programIDs) == 0 {
		return out, nil
	}
	// Both of a program's ids read its one row.
	wide, poster := map[string]bool{}, map[string]bool{}
	var ids []string
	for _, id := range programIDs {
		program, isPoster := strings.CutSuffix(id, posterSuffix)
		if !wide[program] && !poster[program] {
			ids = append(ids, program)
		}
		if isPoster {
			poster[program] = true
		} else {
			wide[program] = true
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.icon_ciphertext, p.images_ciphertext, p.title, p.subtitle, p.description, p.season_number, p.episode_number, g.id,
			COALESCE(p.epg_generation, 0) || '/' || COALESCE(extract(epoch FROM g.last_refresh_at)::bigint, 0)
		FROM tv_epg_programs p
		JOIN tv_channels c ON c.id = p.channel_id
		JOIN tv_sources src ON src.id = c.source_id
		JOIN tv_epg_sources g ON g.id = p.epg_source_id AND g.enabled
		WHERE p.id = ANY($1) AND p.origin = $2 AND (p.icon_ciphertext <> '' OR p.images_ciphertext <> '') AND c.source_id <> $3
		  AND c.enabled AND c.present AND src.enabled`, ids, tv.ProgramOriginXMLTV, tv.ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, icon, sealed, title, subtitle, description, guideID, stamp string
		var season, episode *int
		if err := rows.Scan(&id, &icon, &sealed, &title, &subtitle, &description, &season, &episode, &guideID, &stamp); err != nil {
			return nil, err
		}
		store := &Store{cipher: s.cipher}
		// The typed images, as epg.Publisher stores them.
		type moved struct {
			Address string
			At      int64
		}
		var images struct {
			Owner, Still, Backdrop, Poster string
			Saved                          struct{ Icon, Still, Backdrop, Poster moved }
		}
		if plain := store.open(sealed, secret.RowAAD(programTable, programImagesColumn, id)); plain != "" {
			_ = json.Unmarshal([]byte(plain), &images) // the column holds what the publisher wrote
		}
		iconAddress := store.open(icon, secret.RowAAD(programTable, programIconColumn, id))
		if images.Owner != "" && images.Owner != livetv.GuideImagesOwner(iconAddress, title, subtitle, description, season, episode) {
			// A server that does not know the column wrote another program
			// over it.
			images.Still, images.Backdrop, images.Poster, images.Saved = "", "", "", struct{ Icon, Still, Backdrop, Poster moved }{}
		}
		add := func(subject, slot, address string, was moved) {
			if address == "" {
				return
			}
			c := Candidate{Address: livetv.NewSecret(address), Origin: OriginGuide, SourceID: guideID, Stamp: stamp}
			if was.Address != "" {
				// Other programs may name the address it left, or the one it
				// has, and may not when theirs move: it is fetched under a
				// name of its own.
				old := c
				old.Address, old.MovedAt = livetv.NewSecret(was.Address), time.Unix(was.At, 0)
				out[subject] = append(out[subject], old)
				c.SavedAs = livetv.NewSecret("moved\x00" + id + "\x00" + slot + "\x00" + was.Address)
			}
			if !slices.ContainsFunc(out[subject], func(o Candidate) bool { return o.MovedAt.IsZero() && o.identity() == c.identity() }) {
				out[subject] = append(out[subject], c)
			}
		}
		if wide[id] {
			add(id, "still", images.Still, images.Saved.Still)
			add(id, "backdrop", images.Backdrop, images.Saved.Backdrop)
			add(id, "icon", iconAddress, images.Saved.Icon)
		}
		if poster[id] {
			add(PosterID(id), "poster", images.Poster, images.Saved.Poster)
		}
	}
	return out, rows.Err()
}

// Programs are warmed for programsAhead, and again every programsAgain, as
// later ones come within it.
const (
	programsAhead = 24 * time.Hour
	programsAgain = 6 * time.Hour
)

// ProgramWarmer has a service save the wide pictures of the next day's programs
// before anyone asks (WarmReader), while Ahead says so. Posters, which only an
// opened program shows, are saved when they are seen.
type ProgramWarmer struct {
	*ProgramStore
	Ahead func(context.Context) (bool, error)
}

// WarmStamps answers a stamp for each guide source that is turned on, which
// changes with its settings, each refresh, and every programsAgain.
func (w ProgramWarmer) WarmStamps(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if ahead, err := w.Ahead(ctx); err != nil || !ahead {
		return out, err
	}
	rows, err := w.db.Query(ctx, `
		SELECT id, config_generation || '/' || COALESCE(last_refresh_at::text, '') FROM tv_epg_sources WHERE enabled`)
	if err != nil {
		return nil, err
	}
	turn := strconv.FormatInt(time.Now().Unix()/int64(programsAgain/time.Second), 10)
	defer rows.Close()
	for rows.Next() {
		var id, stamp string
		if err := rows.Scan(&id, &stamp); err != nil {
			return nil, err
		}
		out[warmGuidePrefix+id] = stamp + "/" + turn
	}
	return out, rows.Err()
}

// WarmChannels answers the programs of a guide source, those on a channel a
// viewer can see, that are on now or start within programsAhead, soonest first.
func (w ProgramWarmer) WarmChannels(ctx context.Context, key string) ([]string, error) {
	guideID, ok := strings.CutPrefix(key, warmGuidePrefix)
	if !ok {
		return nil, nil
	}
	now := time.Now()
	rows, err := w.db.Query(ctx, `
		SELECT p.id FROM tv_channels c
		JOIN tv_sources src ON src.id = c.source_id AND src.enabled
		JOIN tv_epg_programs p ON p.channel_id = c.id AND p.end_at > $2 AND p.start_at < $3
		WHERE c.guide_source_id = $1 AND c.enabled AND c.present AND p.epg_source_id = $1 AND p.origin = 'xmltv'
		  AND (p.icon_ciphertext <> '' OR p.has_wide_image)
		ORDER BY p.start_at, p.id`, guideID, now, now.Add(programsAhead))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
