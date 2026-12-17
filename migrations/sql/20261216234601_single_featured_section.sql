-- +goose Up
-- A page has one hero banner. Older servers let several rows stay featured on
-- one surface; keep the first visible hero (enabled rows first, then display
-- order) and demote the rest, clearing their web_only flag with featured.
-- +goose StatementBegin
UPDATE page_sections
SET featured = false,
    web_only = false,
    updated_at = NOW()
WHERE featured
  AND section_type = 'collection_posters';
-- +goose StatementEnd

-- +goose StatementBegin
WITH ranked AS (
    SELECT id,
           row_number() OVER (
               PARTITION BY scope, library_id
               ORDER BY enabled DESC, position ASC, id ASC
           ) AS hero_rank
    FROM page_sections
    WHERE featured
)
UPDATE page_sections p
SET featured = false,
    web_only = false,
    updated_at = NOW()
FROM ranked r
WHERE p.id = r.id
  AND r.hero_rank > 1;
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE page_sections
SET web_only = false,
    updated_at = NOW()
WHERE web_only
  AND NOT featured;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- The demoted rows cannot be told apart from rows an administrator turned off.
SELECT 1;
-- +goose StatementEnd
