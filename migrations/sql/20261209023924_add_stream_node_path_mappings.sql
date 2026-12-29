-- +goose Up
-- +goose StatementBegin
-- path_mappings places folders of the catalog's paths elsewhere on a
-- transcode node with local source access, for a node whose library mount
-- does not sit at the API servers' paths (a Mac that mounts the library's SMB
-- share under /Volumes): a JSON array of {"server_path", "node_path"}
-- objects. It reaches the node in its configuration document, so the trigger
-- below compares it. A proxy reads no sources, so it holds none.
ALTER TABLE public.stream_nodes
    ADD COLUMN path_mappings jsonb NOT NULL DEFAULT '[]'::jsonb
        CONSTRAINT stream_nodes_path_mappings_check
            CHECK (jsonb_typeof(path_mappings) = 'array' AND (type = 'transcode' OR path_mappings = '[]'::jsonb));

CREATE OR REPLACE FUNCTION public.track_stream_node_configuration()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF ROW(NEW.name, NEW.type, NEW.url, NEW.public_url, NEW.enabled,
               NEW.node_group, NEW.max_jobs, NEW.max_bandwidth_kbps,
               NEW.hw_accel_override, NEW.hw_device_override,
               NEW.download_artifact_dir_override, NEW.download_artifact_max_bytes_override,
               NEW.source_access, NEW.path_mappings)
           IS NOT DISTINCT FROM
           ROW(OLD.name, OLD.type, OLD.url, OLD.public_url, OLD.enabled,
               OLD.node_group, OLD.max_jobs, OLD.max_bandwidth_kbps,
               OLD.hw_accel_override, OLD.hw_device_override,
               OLD.download_artifact_dir_override, OLD.download_artifact_max_bytes_override,
               OLD.source_access, OLD.path_mappings) THEN
            NEW.admin_revision := OLD.admin_revision;
            RETURN NEW;
        END IF;
        NEW.admin_revision := nextval('stream_node_admin_revision_seq');
    END IF;
    -- This update commits or rolls back with the configuration write. It is a
    -- durable invalidation marker, not an acknowledgement from every replica.
    UPDATE stream_node_pool_generation SET generation = generation + 1 WHERE singleton;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.track_stream_node_configuration()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF ROW(NEW.name, NEW.type, NEW.url, NEW.public_url, NEW.enabled,
               NEW.node_group, NEW.max_jobs, NEW.max_bandwidth_kbps,
               NEW.hw_accel_override, NEW.hw_device_override,
               NEW.download_artifact_dir_override, NEW.download_artifact_max_bytes_override,
               NEW.source_access)
           IS NOT DISTINCT FROM
           ROW(OLD.name, OLD.type, OLD.url, OLD.public_url, OLD.enabled,
               OLD.node_group, OLD.max_jobs, OLD.max_bandwidth_kbps,
               OLD.hw_accel_override, OLD.hw_device_override,
               OLD.download_artifact_dir_override, OLD.download_artifact_max_bytes_override,
               OLD.source_access) THEN
            NEW.admin_revision := OLD.admin_revision;
            RETURN NEW;
        END IF;
        NEW.admin_revision := nextval('stream_node_admin_revision_seq');
    END IF;
    -- This update commits or rolls back with the configuration write. It is a
    -- durable invalidation marker, not an acknowledgement from every replica.
    UPDATE stream_node_pool_generation SET generation = generation + 1 WHERE singleton;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

ALTER TABLE public.stream_nodes
    DROP COLUMN IF EXISTS path_mappings;
-- +goose StatementEnd
