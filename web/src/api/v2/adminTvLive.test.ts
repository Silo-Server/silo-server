import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import {
  listAdminTvSourceChannelPage,
  listAdminTvSourceGroups,
  switchAdminTvSourceChannels,
} from "./adminTvLive";

function json(body: unknown) {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}
const channel = (id: string) => ({ channel_id: id, name: id });
const group = (name: string) => ({ name, channel_count: 2, present_count: 2, enabled_count: 1 });

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account-a");
  setRefreshToken("refresh-a");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => vi.unstubAllGlobals());

describe("source channels", () => {
  it("reads one page with the server's filters, and says where the next begins", async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValue(
        json({ items: [channel("a"), channel("b")], page: { has_more: true, next_cursor: "c1" } }),
      );
    vi.stubGlobal("fetch", fetch);
    const controller = new AbortController();
    const page = await listAdminTvSourceChannelPage(
      "s1",
      { limit: 50, group: "News", enabled: false, matched: false, q: "one", cursor: "c0" },
      undefined,
      controller.signal,
    );
    expect(page.items.map((c) => c.channel_id)).toEqual(["a", "b"]);
    expect(page.nextCursor).toBe("c1");
    expect(fetch).toHaveBeenCalledTimes(1);
    const url = new URL(String(fetch.mock.calls[0]![0]), "http://x");
    expect(url.pathname).toBe("/api/v2/admin/tv/sources/s1/channels");
    expect(Object.fromEntries(url.searchParams)).toEqual({
      limit: "50",
      group: "News",
      enabled: "false",
      matched: "false",
      q: "one",
      cursor: "c0",
    });
  });
  it("requests only the selected page of groups with the current search", async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(
        json({ items: [group("A")], page: { has_more: true, next_cursor: "g1" } }),
      )
      .mockResolvedValueOnce(json({ items: [group("B")], page: { has_more: false } }));
    vi.stubGlobal("fetch", fetch);
    const first = await listAdminTvSourceGroups("s1", { q: "news" });
    expect(first.items).toEqual([group("A")]);
    expect(fetch).toHaveBeenCalledTimes(1);
    const second = await listAdminTvSourceGroups("s1", { q: "news", cursor: first.nextCursor });
    expect(second.items).toEqual([group("B")]);
    expect(second.nextCursor).toBeUndefined();
    const url = new URL(String(fetch.mock.calls[1]![0]), "http://x");
    expect(Object.fromEntries(url.searchParams)).toEqual({ limit: "50", cursor: "g1", q: "news" });
  });
  it("refuses a page of groups that repeats its cursor", async () => {
    vi.stubGlobal(
      "fetch",
      vi
        .fn<typeof globalThis.fetch>()
        .mockImplementation(async () =>
          json({ items: [group("A")], page: { has_more: true, next_cursor: "same" } }),
        ),
    );
    await expect(listAdminTvSourceGroups("s1", { cursor: "same" })).rejects.toThrow("pagination");
  });
  it("turns channels on or off in one request", async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValue(json({ matched: 3, changed: 2 }));
    vi.stubGlobal("fetch", fetch);
    const result = await switchAdminTvSourceChannels("s1", { enabled: true, groups: ["News"] });
    expect(result).toEqual({ matched: 3, changed: 2 });
    const [url, init] = fetch.mock.calls[0]!;
    expect(String(url)).toBe("/api/v2/admin/tv/sources/s1/channels/switch");
    expect(JSON.parse(String(init?.body))).toEqual({ enabled: true, groups: ["News"] });
  });
});
