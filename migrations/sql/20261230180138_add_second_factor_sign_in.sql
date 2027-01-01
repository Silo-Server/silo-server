-- +goose Up
-- Two-step sign-in (docs/auth-api.md, "Two-step sign-in"). An account whose
-- enrolled flag is on needs a second factor beside its Silo or directory
-- (LDAP) password. No account is enrolled by this migration, and existing
-- sessions are unchanged.
--
-- The first three tables may exist already: a full restore of an older backup
-- creates them to keep this server's enrolled accounts protected
-- (secondFactorSchema in internal/backup, which must match them).

-- One row per account that ever set a factor up. enrolled is kept apart from
-- the factors, so an account whose factor rows are lost stays refused rather
-- than falling back to its password. generation changes with every factor
-- change, which ends the challenges issued before it.
CREATE TABLE IF NOT EXISTS public.auth_second_factor_accounts (
    user_id bigint PRIMARY KEY REFERENCES public.users(id) ON DELETE CASCADE,
    enrolled boolean NOT NULL DEFAULT false,
    generation bigint NOT NULL DEFAULT 1,
    recovery_codes_created_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- totp_secret is encrypted with the row's id as its context. A row without
-- confirmed_at is an enrollment still waiting for its first code: it counts
-- for nothing, and only the session that began it can confirm it.
CREATE TABLE IF NOT EXISTS public.auth_second_factors (
    id uuid PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    kind text NOT NULL CONSTRAINT auth_second_factors_kind_check CHECK (kind IN ('totp')),
    totp_secret text,
    totp_last_step bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    confirmed_at timestamptz,
    last_used_at timestamptz,
    pending_session_id text,
    pending_generation bigint,
    pending_password_mark bytea,
    pending_expires_at timestamptz,
    CONSTRAINT auth_second_factors_totp_secret_check CHECK (kind <> 'totp' OR (totp_secret IS NOT NULL AND totp_secret LIKE 'enc:%')),
    CONSTRAINT auth_second_factors_pending_check CHECK (confirmed_at IS NOT NULL OR
        (pending_session_id IS NOT NULL AND pending_generation IS NOT NULL
            AND pending_password_mark IS NOT NULL AND pending_expires_at IS NOT NULL))
);
CREATE INDEX auth_second_factors_user_idx ON public.auth_second_factors (user_id);
CREATE UNIQUE INDEX auth_second_factors_confirmed_totp_idx ON public.auth_second_factors (user_id)
    WHERE kind = 'totp' AND confirmed_at IS NOT NULL;
CREATE UNIQUE INDEX auth_second_factors_pending_totp_idx ON public.auth_second_factors (user_id)
    WHERE kind = 'totp' AND confirmed_at IS NULL;

-- Only the hash of a recovery code is stored. A used code keeps its row.
CREATE TABLE IF NOT EXISTS public.auth_recovery_codes (
    id uuid PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    code_hash bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    used_at timestamptz,
    CONSTRAINT auth_recovery_codes_user_hash_key UNIQUE (user_id, code_hash)
);

-- A sign-in whose password matched and that waits for its second step. The
-- row is deleted when it opens a session. One that expired or had its last
-- wrong answer stays until later password sign-ins replace it. A challenge
-- answers only the kind of sign-in it was issued for.
CREATE TABLE public.auth_sign_in_challenges (
    id uuid PRIMARY KEY,
    token_hash text NOT NULL UNIQUE,
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    purpose text NOT NULL CONSTRAINT auth_sign_in_challenges_purpose_check CHECK (purpose IN ('sign_in', 'app_sign_in')),
    evidence text NOT NULL CONSTRAINT auth_sign_in_challenges_evidence_check
        CHECK (evidence IN ('password', 'directory_password')),
    password_mark bytea NOT NULL,
    identity_id bigint REFERENCES public.plugin_auth_identities(id) ON DELETE CASCADE,
    generation bigint NOT NULL,
    known_address boolean NOT NULL,
    wrong_answers integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    CONSTRAINT auth_sign_in_challenges_identity_check CHECK ((evidence = 'directory_password') = (identity_id IS NOT NULL))
);
CREATE INDEX auth_sign_in_challenges_user_idx ON public.auth_sign_in_challenges (user_id, created_at);
CREATE INDEX auth_sign_in_challenges_identity_idx ON public.auth_sign_in_challenges (identity_id) WHERE identity_id IS NOT NULL;

-- Wrong second-step answers per account, one row for each kind of code and
-- each origin: a session of the account, a sign-in from an address in
-- auth_second_factor_addresses, or any other sign-in. Guessing from elsewhere
-- therefore cannot lock the account's own people out.
CREATE TABLE public.auth_second_factor_attempts (
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    lane text NOT NULL CONSTRAINT auth_second_factor_attempts_lane_check CHECK (lane IN ('code', 'recovery_code')),
    origin text NOT NULL CONSTRAINT auth_second_factor_attempts_origin_check CHECK (origin IN ('session', 'known_address', 'other')),
    window_started_at timestamptz NOT NULL,
    failures integer NOT NULL,
    PRIMARY KEY (user_id, lane, origin)
);

-- Addresses where the account's second step succeeded in the last 30 days,
-- the newest 20 of an account.
CREATE TABLE public.auth_second_factor_addresses (
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    address text NOT NULL,
    last_used_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, address)
);

-- What proved the person when a session opened. NULL on sessions older than
-- the record and on sessions a server of the previous release opens. The
-- checks are added NOT VALID, which reads no row: every stored row has NULL
-- in both columns, and both checks accept that. second_factor_generation is
-- the generation of the account's factors when second_factor_at was written.
ALTER TABLE public.auth_sessions
    ADD COLUMN sign_in_evidence text,
    ADD COLUMN second_factor_at timestamptz,
    ADD COLUMN second_factor_generation bigint,
    ADD CONSTRAINT auth_sessions_sign_in_evidence_check CHECK (sign_in_evidence IN (
        'password', 'directory_password', 'password_second_factor', 'directory_password_second_factor',
        'provider', 'network', 'app_key', 'device_login', 'impersonation', 'demo', 'setup')) NOT VALID,
    ADD CONSTRAINT auth_sessions_second_factor_at_check CHECK (second_factor_at IS NOT NULL
        OR sign_in_evidence IS NULL
        OR sign_in_evidence NOT IN ('password_second_factor', 'directory_password_second_factor')) NOT VALID;

-- The last line of defense: whatever path inserts it, a server of the
-- previous release included, an enrolled account gets no session on a
-- password alone or without a record of what proved the person.
-- +goose StatementBegin
CREATE FUNCTION public.auth_sessions_require_second_factor() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (NEW.sign_in_evidence IS NULL OR NEW.sign_in_evidence IN ('password', 'directory_password'))
        AND EXISTS (SELECT 1 FROM public.auth_second_factor_accounts a WHERE a.user_id = NEW.user_id AND a.enrolled) THEN
        RAISE EXCEPTION 'this account needs a second factor to sign in'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'auth_sessions_second_factor_required';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER auth_sessions_require_second_factor BEFORE INSERT ON public.auth_sessions
    FOR EACH ROW EXECUTE FUNCTION public.auth_sessions_require_second_factor();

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

-- The generation of the account's second factors when a linking flow's ticket
-- was asked for, kept by every step of the flow (0: none yet, and flows that
-- link nothing). Turning two-step sign-in on removes the flows it can see;
-- one that a server holds in between is refused by this.
ALTER TABLE public.oauth_link_tickets ADD COLUMN second_factor_generation bigint NOT NULL DEFAULT 0;
ALTER TABLE public.oauth_native_starts ADD COLUMN second_factor_generation bigint NOT NULL DEFAULT 0;
ALTER TABLE public.oauth_sessions ADD COLUMN second_factor_generation bigint NOT NULL DEFAULT 0;
ALTER TABLE public.oauth_pending_links ADD COLUMN second_factor_generation bigint NOT NULL DEFAULT 0;

-- +goose Down
-- Rolling back would let enrolled accounts in with their password alone, so
-- it is refused while there are any: each turns two-step sign-in off, or an
-- administrator resets it (silo auth second-factor reset). Lock first, so the
-- check also sees an enrollment in flight.
LOCK TABLE public.auth_second_factor_accounts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.auth_second_factor_accounts WHERE enrolled) THEN
        RAISE EXCEPTION 'two-step sign-in cannot be rolled back while accounts use it; turn it off for each account first (silo auth second-factor reset)';
    END IF;
END;
$$;
-- +goose StatementEnd
ALTER TABLE public.oauth_pending_links DROP COLUMN second_factor_generation;
ALTER TABLE public.oauth_sessions DROP COLUMN second_factor_generation;
ALTER TABLE public.oauth_native_starts DROP COLUMN second_factor_generation;
ALTER TABLE public.oauth_link_tickets DROP COLUMN second_factor_generation;
DELETE FROM public.oauth_completions WHERE sign_in_evidence IS NOT NULL;
ALTER TABLE public.oauth_completions
    DROP CONSTRAINT oauth_completions_proof_check,
    DROP COLUMN source_session_id,
    DROP COLUMN second_factor_at,
    DROP COLUMN second_factor_generation,
    DROP COLUMN password_mark,
    DROP COLUMN sign_in_evidence;
DELETE FROM public.oauth_native_starts WHERE installation_id IS NULL;
ALTER TABLE public.oauth_native_starts ALTER COLUMN installation_id SET NOT NULL;
DROP TABLE public.auth_app_sign_ins;
DROP TRIGGER auth_sessions_require_second_factor ON public.auth_sessions;
DROP FUNCTION public.auth_sessions_require_second_factor();
ALTER TABLE public.auth_sessions
    DROP COLUMN second_factor_generation,
    DROP COLUMN second_factor_at,
    DROP COLUMN sign_in_evidence;
DROP TABLE public.auth_second_factor_addresses;
DROP TABLE public.auth_second_factor_attempts;
DROP TABLE public.auth_sign_in_challenges;
DROP TABLE public.auth_recovery_codes;
DROP TABLE public.auth_second_factors;
DROP TABLE public.auth_second_factor_accounts;
