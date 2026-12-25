package watchtogether

import "github.com/jackc/pgx/v5/pgxpool"

// GuestStore reads and writes invites, seats and guest streams.
type GuestStore struct{ pool *pgxpool.Pool }

func NewGuestStore(pool *pgxpool.Pool) *GuestStore { return &GuestStore{pool: pool} }
