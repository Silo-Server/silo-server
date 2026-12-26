-- +goose Up
-- How unevenly a live channel arrives, by the output that measured it: the
-- longest a player had to last from one burst to the next. The next viewer
-- starts that much further from live. Disposable: a server measures it again.
CREATE TABLE IF NOT EXISTS public.tv_channel_gaps (
    channel_id text NOT NULL REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    output text NOT NULL,
    gap_ms integer NOT NULL CHECK (gap_ms > 0),
    measured_at timestamptz NOT NULL,
    -- How often it was found uneven, which is what remember_until follows.
    times integer NOT NULL DEFAULT 1,
    counted_at timestamptz NOT NULL,
    remember_until timestamptz NOT NULL,
    PRIMARY KEY (channel_id, output)
);

-- The distance from live an administrator set for a channel, in place of the
-- measured one. No row is automatic.
CREATE TABLE IF NOT EXISTS public.tv_channel_delays (
    channel_id text PRIMARY KEY REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    delay_seconds integer NOT NULL CHECK (delay_seconds BETWEEN 6 AND 30),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- How often and how long a session's picture stopped to wait for more, as its
-- player said; NULL from one that does not count.
ALTER TABLE public.tv_live_history
    ADD COLUMN IF NOT EXISTS stall_count integer,
    ADD COLUMN IF NOT EXISTS stalled_ms bigint;

-- +goose Down
ALTER TABLE public.tv_live_history
    DROP COLUMN IF EXISTS stalled_ms,
    DROP COLUMN IF EXISTS stall_count;
DROP TABLE IF EXISTS public.tv_channel_delays;
DROP TABLE IF EXISTS public.tv_channel_gaps;
