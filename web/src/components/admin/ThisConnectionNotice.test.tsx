// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { CONNECTION_QUERY_KEY } from "@/player/bandwidth-probe";
import { ThisConnectionNotice } from "./ThisConnectionNotice";

const read = vi.hoisted(() => vi.fn());
vi.mock("@/player/bandwidth-probe", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/player/bandwidth-probe")>()),
  readPlaybackConnection: read,
}));

afterEach(cleanup);

function show(cached?: object) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  if (cached) client.setQueryData(CONNECTION_QUERY_KEY, cached);
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ThisConnectionNotice />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return client;
}

it.each(["local", "remote"])("says the connection counts as %s", async (location) => {
  // The connection label can differ from the answer that picks the limit.
  read.mockResolvedValue({ connection: "provider:x", stream_location: location });
  show();
  expect(await screen.findByText(new RegExp(`counts as ${location}`))).toBeTruthy();
});

it("says nothing on an older server or after a failed read", async () => {
  read.mockResolvedValue({ connection: "local" });
  const older = show();
  await waitFor(() => expect(older.getQueryState(CONNECTION_QUERY_KEY)?.status).toBe("success"));
  expect(screen.queryByText(/counts as/)).toBeNull();
  cleanup();

  // An answer kept from an earlier visit is not this visit's answer.
  read.mockRejectedValue(new Error("offline"));
  const failed = show({ connection: "local", stream_location: "local" });
  expect(screen.queryByText(/counts as/)).toBeNull();
  await waitFor(() => expect(failed.getQueryState(CONNECTION_QUERY_KEY)?.status).toBe("error"));
  expect(screen.queryByText(/counts as/)).toBeNull();
});

it("drops the answer from the network left until the new one arrives", async () => {
  read.mockResolvedValue({ connection: "local", stream_location: "local" });
  const client = show();
  await screen.findByText(/counts as local/);

  // The probe schedule invalidates the query on a network change.
  let answer = (_: object) => {};
  read.mockReturnValue(new Promise<object>((resolve) => (answer = resolve)));
  act(() => void client.invalidateQueries({ queryKey: CONNECTION_QUERY_KEY }));
  await waitFor(() => expect(screen.queryByText(/counts as/)).toBeNull());
  answer({ connection: "remote", stream_location: "remote" });
  expect(await screen.findByText(/counts as remote/)).toBeTruthy();
});
