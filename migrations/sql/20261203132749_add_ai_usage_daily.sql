-- +goose Up
-- Daily AI usage per provider, model and feature, summed across every API
-- replica. Rows are small and few, so they are kept indefinitely.
CREATE TABLE public.ai_usage_daily (
    day                 date             NOT NULL,
    provider_id         text             NOT NULL,
    model               text             NOT NULL,
    feature             text             NOT NULL,
    requests            bigint           NOT NULL DEFAULT 0,
    input_tokens        bigint           NOT NULL DEFAULT 0,
    cached_input_tokens bigint           NOT NULL DEFAULT 0,
    output_tokens       bigint           NOT NULL DEFAULT 0,
    audio_seconds       double precision NOT NULL DEFAULT 0,
    PRIMARY KEY (day, provider_id, model, feature)
);

-- +goose Down
DROP TABLE IF EXISTS public.ai_usage_daily;
