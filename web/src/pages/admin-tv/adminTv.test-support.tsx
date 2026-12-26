import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter, Route, Routes } from "react-router";

import type { AdminTvChannel, AdminTvCollection } from "@/api/v2/adminTv";

/** The request context a page captures as its authority; any stable value does. */
export const TEST_AUTHORITY = {
  accessToken: "test",
  authContextVersion: 1,
  serverOrigin: "",
  profileId: "owner",
  profileToken: null,
};

/** Answers a mocked `v2` call with `body`, handing `headers` to its `onResponse`. */
export function reply(options: unknown, body: unknown, headers: Record<string, string> = {}) {
  (options as { onResponse?: (response: Response) => void } | undefined)?.onResponse?.(
    new Response(null, { headers }),
  );
  return Promise.resolve(body) as never;
}

export function tvChannel(overrides: Partial<AdminTvChannel> = {}): AdminTvChannel {
  return {
    id: "7",
    name: "Movie Night",
    number: "12",
    mode: "scheduled",
    enabled: true,
    guide_min_duration_seconds: 300,
    etag: '"c1"',
    tags: [],
    collection_ids: [],
    schedule: {},
    created_at: "2026-12-01T00:00:00.000Z",
    updated_at: "2026-12-01T00:00:00.000Z",
    ...overrides,
  };
}

export function tvCollection(overrides: Partial<AdminTvCollection> = {}): AdminTvCollection {
  return {
    id: "3",
    name: "Kids",
    channel_ids: [],
    groups: [],
    left_out_channel_ids: [],
    channel_count: (overrides.channel_ids ?? []).length,
    channel_order: "manual",
    default_visible: false,
    etag: '"k1"',
    granted_profile_count: 0,
    sort_order: 0,
    created_at: "2026-12-01T00:00:00.000Z",
    updated_at: "2026-12-01T00:00:00.000Z",
    ...overrides,
  };
}

/** Renders `page` at `entry` under the route `path`, with a fresh query client. */
export function renderTvPage(page: ReactNode, path = "/", entry = "/") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path={path} element={page} />
          <Route path="*" element={null} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

/** The channel rows of the admin channel list, its header row left out. */
export function channelRows() {
  return screen.getAllByRole("row").filter((row) => row.querySelector('[role="cell"]'));
}

/** The row of the admin channel list of the channel `name`. */
export function channelRow(name: string) {
  const row = screen
    .getByText(name, { selector: "[data-testid=channel-name]" })
    .closest<HTMLElement>('[role="row"]');
  if (!row) throw new Error(`no row for ${name}`);
  return row;
}

/** The cell of `row` under the column header named `column`. */
export function cellIn(row: HTMLElement, column: string) {
  const index = screen
    .getAllByRole("columnheader")
    .findIndex((header) => header === screen.getByRole("columnheader", { name: column }));
  const cell = within(row).getAllByRole("cell")[index];
  if (!cell) throw new Error(`no ${column} cell`);
  return cell;
}
