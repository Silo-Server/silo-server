package channellogo

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Program images' addresses are encrypted in their program's row, under its
// id (epg.Publisher).
const (
	programTable      = "tv_epg_programs"
	programIconColumn = "icon_ciphertext"
)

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

// Candidates answers each program's image address, with the guide source
// that named it. Only the programs a viewer's guide shows are answered: a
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
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.icon_ciphertext, g.id,
			COALESCE(p.epg_generation, 0) || '/' || COALESCE(extract(epoch FROM g.last_refresh_at)::bigint, 0)
		FROM tv_epg_programs p
		JOIN tv_channels c ON c.id = p.channel_id
		JOIN tv_sources src ON src.id = c.source_id
		JOIN tv_epg_sources g ON g.id = p.epg_source_id AND g.enabled
		WHERE p.id = ANY($1) AND p.origin = $2 AND p.icon_ciphertext <> '' AND c.source_id <> $3
		  AND c.enabled AND c.present AND src.enabled`, programIDs, tv.ProgramOriginXMLTV, tv.ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, icon, guideID, stamp string
		if err := rows.Scan(&id, &icon, &guideID, &stamp); err != nil {
			return nil, err
		}
		if address := (&Store{cipher: s.cipher}).open(icon, secret.RowAAD(programTable, programIconColumn, id)); address != "" {
			out[id] = []Candidate{{Address: livetv.NewSecret(address), Origin: OriginGuide, SourceID: guideID, Stamp: stamp}}
		}
	}
	return out, rows.Err()
}
