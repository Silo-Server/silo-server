import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, vi } from "vitest";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { reply, TEST_AUTHORITY } from "../adminTv.test-support";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/components/UnsavedChangesGuard", () => ({ UnsavedChangesGuard: () => null }));

export const page = (items: unknown[], next?: string) => ({
  items,
  page: next ? { has_more: true, next_cursor: next } : { has_more: false },
});

/** The reads beside the ones a test is about: one source, two collections. */
const BACKGROUND: Record<string, (options: unknown) => unknown> = {
  // Eleven accounts that can sign in, and one that cannot.
  "GET /api/v2/admin/users": () => ({
    items: Array.from({ length: 12 }, (_, i) => ({
      id: String(i + 1),
      enabled: i > 0,
      access_group_id: null,
      library_ids: null,
      effective_policy: { library_ids: null },
    })),
    page: { has_more: false },
  }),
  "GET /api/v2/admin/tv/sources": (options) =>
    reply(options, { items: [{ id: "s1", name: "Rooftop antenna", kind: "tuner" }] }),
  "GET /api/v2/admin/tv/collections": (options) =>
    reply(
      options,
      page([
        { id: "c1", name: "Cartoons", channel_ids: [] },
        { id: "c2", name: "News", channel_ids: [] },
      ]),
    ),
};

type Answer = (options: unknown) => unknown;

export function serve(answers: Record<string, Answer>) {
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const answer = answers[op] ?? BACKGROUND[op];
    if (!answer) throw new Error(`unexpected ${op}`);
    return answer(options);
  }) as never);
}

export function sentAll(op: string) {
  return vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(
      ([, options]) =>
        options as {
          body?: unknown;
          headers?: Record<string, string>;
          path?: Record<string, string>;
          query?: Record<string, unknown>;
        },
    );
}

/** Opens the picker labelled `name` and picks the option `option`. */
export async function pick(name: string, option: string | RegExp) {
  fireEvent.click(await screen.findByRole("combobox", { name }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

beforeEach(() => {
  vi.mocked(v2).mockReset();
  stubRadixDom();
});
afterEach(cleanup);

export const SETTINGS = {
  enabled: true,
  live_enabled: true,
  scratch_max_bytes: 16 * 2 ** 30,
  lineup_cache_mib: 256,
  timeshift_window_seconds: 1800,
  access_mode: "everyone",
  restricted_access: { accounts: 9, administrators: 9 },
};

export const GROUP_ACCESS = "GET /api/v2/admin/tv/access/groups/{group_id}";
export const GROUP_WRITE = "PUT /api/v2/admin/tv/access/groups/{group_id}";

export function allowances(
  mode: string,
  targets: { target: unknown; channels?: number }[] | unknown[],
  group = "3",
) {
  return {
    subject: { kind: "group", group_id: group, name: group === "3" ? "Family" : "Guests" },
    mode,
    allowances: (targets as unknown[]).map((entry) => {
      const item = entry as { target?: unknown; channels?: number };
      const target = item.target ?? entry;
      return {
        target,
        source_name: "Rooftop antenna",
        collection_name: "Cartoons",
        channels: item.channels ?? 12,
        granted_at: "2026-12-01T00:00:00.000Z",
      };
    }),
  };
}
