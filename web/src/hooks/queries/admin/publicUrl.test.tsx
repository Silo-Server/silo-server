import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";

import { usePublicUrlStatus } from "./publicUrl";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", () => ({ v2: request }));

const ADDRESS = "https://user:secret@silo.example.com";

beforeEach(() => request.mockReset().mockResolvedValue({ reach: "unusable" }));

it.each([
  [true, "GET /api/v2/admin/settings/public-url-status", undefined],
  [false, "POST /api/v2/admin/settings/public-url-status", { address: ADDRESS }],
])("keeps the address out of the request URL (saved: %s)", async (saved, operation, body) => {
  const client = new QueryClient();
  renderHook(() => usePublicUrlStatus(ADDRESS, { saved }), {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  await waitFor(() => expect(request).toHaveBeenCalledTimes(1));
  const [called, options] = request.mock.calls[0]!;
  expect(called).toBe(operation);
  expect(options.body).toEqual(body);
  expect(options).not.toHaveProperty("query");
  expect(options).not.toHaveProperty("path");
});
