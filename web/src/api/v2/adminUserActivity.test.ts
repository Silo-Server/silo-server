import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setProfileToken,
  setRefreshToken,
} from "@/api/client";
import { listAllAdminUserDownloads } from "./adminUserActivity";

function response(body: unknown) {
  return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
}
function url(fetch: ReturnType<typeof vi.fn>, call = 0) {
  return new URL(String(fetch.mock.calls[call]![0]), "http://localhost");
}
function ctx() {
  return captureProfileRequestContext()!;
}

const download = {
  id: "11",
  profile_id: "p1",
  device_id: "dev-a",
  content_id: "series-1",
  episode_id: "ep-1",
  title: "Severance",
  media_type: "series",
  episode: { season_number: 2, episode_number: 1, title: "Hello" },
  status: "ready",
  quality: "original",
  effective_quality: "original",
  delivery_format: "original",
  target_bitrate_kbps: 0,
  file_size: 1_000,
  created_at: "2026-09-28T10:00:00.000Z",
  updated_at: "2026-09-28T10:00:00.000Z",
  completed_at: null,
  status_event_at: null,
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setRefreshToken("refresh");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("walks every download page and refuses a repeated cursor", async () => {
  const fetch = vi
    .fn<typeof globalThis.fetch>()
    .mockResolvedValueOnce(
      response({ items: [download], page: { has_more: true, next_cursor: "a" } }),
    )
    .mockResolvedValueOnce(
      response({ items: [{ ...download, id: "12" }], page: { has_more: false } }),
    );
  vi.stubGlobal("fetch", fetch);
  const { items: rows, truncated } = await listAllAdminUserDownloads(7, ctx());
  expect(rows.map((row) => row.id)).toEqual(["11", "12"]);
  expect(truncated).toBe(false);
  expect(url(fetch, 0).pathname).toBe("/api/v2/admin/users/7/downloads");
  expect(url(fetch, 0).searchParams.get("limit")).toBe("200");
  expect(url(fetch, 1).searchParams.get("cursor")).toBe("a");
  expect(rows[0]!.completed_at).toBeNull();

  fetch.mockReset();
  fetch
    .mockResolvedValueOnce(
      response({ items: [download], page: { has_more: true, next_cursor: "a" } }),
    )
    .mockResolvedValueOnce(
      response({ items: [download], page: { has_more: true, next_cursor: "a" } }),
    );
  await expect(listAllAdminUserDownloads(7, ctx())).rejects.toThrow(
    "Invalid download page. Reload the page.",
  );
});
