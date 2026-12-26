-- +goose NO TRANSACTION

-- +goose Up
-- The unique credit key starts with content_id. For a particular kind,
-- idx_item_people_kind_content_person covers the same three columns as
-- this index. Cast lists still need a sort on sort_order.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_item_people_content_kind_person;

-- +goose Down
-- A canceled build can leave an invalid index with this name.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_item_people_content_kind_person;
CREATE INDEX CONCURRENTLY idx_item_people_content_kind_person
    ON public.item_people (content_id, kind, person_id);
