-- +goose Up
-- Signing an app in on this server's own page in the system browser
-- (docs/architecture/two-step-sign-in.md, "Apps that sign in through the
-- browser").

-- One row per open sign-in page. flow_hash is the SHA-256 of the ID in the
-- page's address and browser_hash that of the cookie the start set, so only
-- the browser that started the sign-in can go on with it. The row is deleted
-- when the sign-in ends.
CREATE TABLE public.auth_app_sign_ins (
    flow_hash text PRIMARY KEY,
    browser_hash text NOT NULL,
    code_challenge text NOT NULL,
    app_state text NOT NULL,
    start_origin text NOT NULL,
    choose_account boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL
);
CREATE INDEX auth_app_sign_ins_expires_idx ON public.auth_app_sign_ins (expires_at);

-- NULL is a start of the server's own page, which has no plugin.
ALTER TABLE public.oauth_native_starts ALTER COLUMN installation_id DROP NOT NULL;

-- A challenge answers only the kind of sign-in it was issued for.
ALTER TABLE public.auth_sign_in_challenges
    DROP CONSTRAINT auth_sign_in_challenges_purpose_check,
    ADD CONSTRAINT auth_sign_in_challenges_purpose_check CHECK (purpose IN ('sign_in', 'app_sign_in'));

-- What the page proved, checked again when the app redeems its code. NULL
-- evidence is a provider's sign-in. source_session_id is the browser session
-- the person continued with, if they did.
ALTER TABLE public.oauth_completions
    ADD COLUMN sign_in_evidence text,
    ADD COLUMN password_mark bytea,
    ADD COLUMN second_factor_generation bigint,
    ADD COLUMN second_factor_at timestamptz,
    ADD COLUMN source_session_id text NOT NULL DEFAULT '',
    ADD CONSTRAINT oauth_completions_proof_check CHECK (sign_in_evidence IS NULL
        OR (flow_kind = 'native' AND password_mark IS NOT NULL AND second_factor_generation IS NOT NULL));

-- +goose Down
DELETE FROM public.oauth_completions WHERE sign_in_evidence IS NOT NULL;
ALTER TABLE public.oauth_completions
    DROP CONSTRAINT oauth_completions_proof_check,
    DROP COLUMN source_session_id,
    DROP COLUMN second_factor_at,
    DROP COLUMN second_factor_generation,
    DROP COLUMN password_mark,
    DROP COLUMN sign_in_evidence;
DELETE FROM public.auth_sign_in_challenges WHERE purpose = 'app_sign_in';
ALTER TABLE public.auth_sign_in_challenges
    DROP CONSTRAINT auth_sign_in_challenges_purpose_check,
    ADD CONSTRAINT auth_sign_in_challenges_purpose_check CHECK (purpose IN ('sign_in'));
DELETE FROM public.oauth_native_starts WHERE installation_id IS NULL;
ALTER TABLE public.oauth_native_starts ALTER COLUMN installation_id SET NOT NULL;
DROP TABLE public.auth_app_sign_ins;
