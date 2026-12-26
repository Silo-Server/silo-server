-- +goose NO TRANSACTION

-- +goose Up
-- A guide id that several channels of one live source share is kept only for
-- the channels whose names resemble the guide channel's; the others are
-- stored as 'shared_id': unmatched (placeholders, no programs), told apart
-- from 'none' so that an administrator sees why and maps them by hand.
--
-- Outside a transaction, so that no step holds tv_channels' ACCESS EXCLUSIVE
-- lock longer than its own catalog change: the wider check is added NOT
-- VALID under a new name, validated under SHARE UPDATE EXCLUSIVE (writes go
-- on), and only then is the old one dropped and the new one given its name.
-- The table is checked throughout. Each step may run again after an
-- interruption.
ALTER TABLE public.tv_channels DROP CONSTRAINT IF EXISTS tv_channels_guide_match_check_next;
ALTER TABLE public.tv_channels ADD CONSTRAINT tv_channels_guide_match_check_next
    CHECK (guide_match IN ('override', 'guide_id', 'name', 'none', 'off', 'shared_id')) NOT VALID;
ALTER TABLE public.tv_channels VALIDATE CONSTRAINT tv_channels_guide_match_check_next;
ALTER TABLE public.tv_channels DROP CONSTRAINT IF EXISTS tv_channels_guide_match_check;
ALTER TABLE public.tv_channels RENAME CONSTRAINT tv_channels_guide_match_check_next TO tv_channels_guide_match_check;

-- +goose Down
-- An older build knows no 'shared_id': those channels go back to 'none',
-- unmatched as they were, and its next guide refresh matches them by the
-- older rule. The guide source and key the id named go with them, as 'none'
-- carries neither. Then the older check is put back the same way.
UPDATE public.tv_channels SET guide_match = 'none', guide_source_id = NULL, guide_channel_key = '',
    revision = revision + 1, updated_at = now()
WHERE guide_match = 'shared_id';
ALTER TABLE public.tv_channels DROP CONSTRAINT IF EXISTS tv_channels_guide_match_check_next;
ALTER TABLE public.tv_channels ADD CONSTRAINT tv_channels_guide_match_check_next
    CHECK (guide_match IN ('override', 'guide_id', 'name', 'none', 'off')) NOT VALID;
ALTER TABLE public.tv_channels VALIDATE CONSTRAINT tv_channels_guide_match_check_next;
ALTER TABLE public.tv_channels DROP CONSTRAINT IF EXISTS tv_channels_guide_match_check;
ALTER TABLE public.tv_channels RENAME CONSTRAINT tv_channels_guide_match_check_next TO tv_channels_guide_match_check;
