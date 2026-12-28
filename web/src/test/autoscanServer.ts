import type { AutoscanSource } from "@/api/types";

/** A stored polling source, for autoscan form tests. */
export function pollSource(overrides: Partial<AutoscanSource> = {}): AutoscanSource {
  return {
    id: "poll-a",
    plugin_id: "silo.autoscan.arr",
    capability_id: "arr",
    connection_id: "conn-sonarr",
    enabled: true,
    delivery_mode: "poll",
    poll_interval_seconds: null,
    path_rewrites: [{ from: "/data/tv", to: "/mnt/media/tv" }],
    source_config: { lookback: "24h" },
    label: "",
    last_run_at: null,
    last_error: null,
    webhook_configured: false,
    ...overrides,
  };
}
