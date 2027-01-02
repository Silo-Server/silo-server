import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { vi } from "vitest";

import type {
  AdminTvGuideSource,
  AdminTvJob,
  AdminTvSource,
  AdminTvSourceChannel,
} from "@/api/v2/adminTvLive";
import { v2 } from "@/api/v2/request";

import { emptyRead } from "../adminChannelServer.test-support";
import { reply } from "../adminTv.test-support";
import AdminTvGuideSourceDetail from "./AdminTvGuideSourceDetail";
import AdminTvSourceDetail from "./AdminTvSourceDetail";
import AdminTvSources from "./AdminTvSources";

export const page = (items: unknown[]) => ({ items, page: { has_more: false } });

export const source = (over: Partial<AdminTvSource> = {}): AdminTvSource => ({
  id: "s1",
  etag: '"s1"',
  kind: "playlist",
  name: "Example provider",
  enabled: false,
  config_present: true,
  stream_limit: 2,
  number_mode: "source",
  number_start: 1,
  new_channels: "off",
  followed_groups: [],
  remove_unlisted_after_days: 7,
  changes_heavily: false,
  infer_program_kinds: true,
  refresh_interval_seconds: 21600,
  status: "ok",
  channel_count: 3,
  present_count: 3,
  enabled_count: 0,
  present_enabled_count: 0,
  mapped_count: 0,
  unmapped_count: 3,
  removal_due_count: 0,
  removal_stalled: false,
  created_at: "2026-01-02T09:00:00.000Z",
  updated_at: "2026-01-02T09:00:00.000Z",
  ...over,
});

export const guideSource = (over: Partial<AdminTvGuideSource> = {}): AdminTvGuideSource => ({
  id: "g1",
  etag: '"g1"',
  name: "Example guide",
  enabled: true,
  config_present: true,
  refresh_interval_seconds: 43200,
  status: "ok",
  channel_count: 2,
  program_count: 40,
  created_at: "2026-01-02T09:00:00.000Z",
  updated_at: "2026-01-02T09:00:00.000Z",
  ...over,
});

export const channel = (
  index: number,
  over: Partial<AdminTvSourceChannel> = {},
): AdminTvSourceChannel => ({
  channel_id: `ch-${index}`,
  etag: `"e${index}"`,
  name: `Channel ${index}`,
  number: String(index),
  enabled: false,
  present: true,
  name_overridden: false,
  number_overridden: false,
  guide: { match: "none", placeholder_seconds: 3600 },
  ...over,
});

export const job = (state: AdminTvJob["state"], over: Partial<AdminTvJob> = {}): AdminTvJob => ({
  id: "job-1",
  kind: "source_refresh",
  target_id: "s1",
  state,
  terminal: state === "succeeded" || state === "failed",
  created_at: "2026-01-02T09:00:00.000Z",
  forced: false,
  ...over,
});

type Handler = (options: {
  path?: Record<string, string>;
  body?: unknown;
  query?: unknown;
  headers?: Record<string, string>;
}) => unknown;

/** Answers `v2` by operation; an operation with no handler answers an empty list (reads) or throws. */
export function serve(handlers: Record<string, Handler>) {
  vi.mocked(v2).mockImplementation(((op: string, options: never) => {
    const handler = handlers[op];
    if (handler) {
      try {
        const body = handler(options ?? {});
        // A guarded read hands its validator back in the ETag header.
        const etag = (body as { etag?: string } | undefined)?.etag;
        return reply(options, body, etag ? { ETag: etag } : {});
      } catch (error) {
        return Promise.reject(error);
      }
    }
    if (op === "GET /api/v2/admin/tv/settings")
      return reply(options, { enabled: true, live_enabled: true }, { ETag: '"settings"' });
    // No channel shares its number: asked after channels are enabled.
    if (op === "GET /api/v2/admin/tv/channels")
      return reply(options, {
        ...page([]),
        counts: { matching: 0, total: 0, enabled: 0, available: 0 },
      });
    if (op.startsWith("GET ")) return emptyRead(op, options);
    throw new Error(`unexpected ${op}`);
  }) as never);
}

export function calls(op: string) {
  return vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(
      ([, options]) =>
        options as unknown as {
          path?: Record<string, string>;
          query?: Record<string, unknown>;
          body?: unknown;
          headers?: Record<string, string>;
        },
    );
}

export function open(entry: string) {
  const router = createMemoryRouter(
    [
      { path: "/admin/live/sources", element: <AdminTvSources /> },
      { path: "/admin/live/sources/:id", element: <AdminTvSourceDetail /> },
      { path: "/admin/live/guide-sources/:id", element: <AdminTvGuideSourceDetail /> },
    ],
    { initialEntries: [entry] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

export const GET_SOURCE = "GET /api/v2/admin/tv/sources/{source_id}";
export const PATCH_SOURCE = "PATCH /api/v2/admin/tv/sources/{source_id}";
export const CHANNELS = "GET /api/v2/admin/tv/sources/{source_id}/channels";
export const REFRESH = "POST /api/v2/admin/tv/sources/{source_id}/refresh";
export const JOB = "GET /api/v2/admin/tv/jobs/{job_id}";
export const BULK = "PATCH /api/v2/admin/tv/channels/bulk";
