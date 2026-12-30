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
-- row is deleted when it opens a session or has had its last wrong answer.
CREATE TABLE public.auth_sign_in_challenges (
    id uuid PRIMARY KEY,
    token_hash text NOT NULL UNIQUE,
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    purpose text NOT NULL CONSTRAINT auth_sign_in_challenges_purpose_check CHECK (purpose IN ('sign_in')),
    evidence text NOT NULL CONSTRAINT auth_sign_in_challenges_evidence_check
        CHECK (evidence IN ('password', 'directory_password')),
    password_mark bytea NOT NULL,
    identity_id bigint REFERENCES public.plugin_auth_identities(id) ON DELETE CASCADE,
    generation bigint NOT NULL,
    wrong_answers integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    CONSTRAINT auth_sign_in_challenges_identity_check CHECK ((evidence = 'directory_password') = (identity_id IS NOT NULL))
);
CREATE INDEX auth_sign_in_challenges_user_idx ON public.auth_sign_in_challenges (user_id, created_at);
CREATE INDEX auth_sign_in_challenges_identity_idx ON public.auth_sign_in_challenges (identity_id) WHERE identity_id IS NOT NULL;

-- Wrong second-step answers per account, one row for each kind of code.
CREATE TABLE public.auth_second_factor_attempts (
    user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    lane text NOT NULL CONSTRAINT auth_second_factor_attempts_lane_check CHECK (lane IN ('code', 'recovery_code')),
    window_started_at timestamptz NOT NULL,
    failures integer NOT NULL,
    PRIMARY KEY (user_id, lane)
);

-- What proved the person when a session opened. NULL on sessions older than
-- the record and on sessions a server of the previous release opens. The
-- checks are added NOT VALID, which reads no row: every stored row has NULL
-- in both columns, and both checks accept that.
ALTER TABLE public.auth_sessions
    ADD COLUMN sign_in_evidence text,
    ADD COLUMN second_factor_at timestamptz,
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

-- +goose Down
-- Rolling back removes every second factor: enrolled accounts sign in with
-- their password alone again.
DROP TRIGGER auth_sessions_require_second_factor ON public.auth_sessions;
DROP FUNCTION public.auth_sessions_require_second_factor();
ALTER TABLE public.auth_sessions
    DROP COLUMN second_factor_at,
    DROP COLUMN sign_in_evidence;
DROP TABLE public.auth_second_factor_attempts;
DROP TABLE public.auth_sign_in_challenges;
DROP TABLE public.auth_recovery_codes;
DROP TABLE public.auth_second_factors;
DROP TABLE public.auth_second_factor_accounts;
