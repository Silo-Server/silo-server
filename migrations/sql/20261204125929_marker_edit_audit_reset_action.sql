-- +goose Up
-- +goose StatementBegin
-- A reset hands a manually edited or deleted marker kind back to automatic
-- sources, and is recorded apart from a clear, which keeps a manual absence.
ALTER TABLE public.marker_edit_audit
    DROP CONSTRAINT marker_edit_audit_action_check,
    ADD CONSTRAINT marker_edit_audit_action_check
        CHECK (action = ANY (ARRAY['set'::text, 'clear'::text, 'reset'::text]));
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DELETE FROM public.marker_edit_audit WHERE action = 'reset';

ALTER TABLE public.marker_edit_audit
    DROP CONSTRAINT marker_edit_audit_action_check,
    ADD CONSTRAINT marker_edit_audit_action_check
        CHECK (action = ANY (ARRAY['set'::text, 'clear'::text]));
-- +goose StatementEnd
