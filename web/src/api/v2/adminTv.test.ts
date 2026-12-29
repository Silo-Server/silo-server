import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { switchAdminTvChannels, type AdminTvChannelFilter } from "./adminTv";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account-a");
  setRefreshToken("refresh-a");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => vi.unstubAllGlobals());

describe("a switch of every channel a filter keeps", () => {
  it("is never sent for a filter by ids, which the switch does not take", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>();
    vi.stubGlobal("fetch", fetch);
    // Typed as the list's filter, as a caller that got past the compiler would have it.
    const byIds: AdminTvChannelFilter = { ids: ["ch-1"] };
    await expect(switchAdminTvChannels(true, byIds as never, 1)).rejects.toThrow(/ids/);
    const narrowed: AdminTvChannelFilter = { enabled: false, ids: ["ch-1"] };
    await expect(switchAdminTvChannels(true, narrowed as never, 1)).rejects.toThrow(/ids/);
    // Dropped, the ids would have left "every channel" and "every channel that is off".
    expect(fetch).not.toHaveBeenCalled();
    // @ts-expect-error -- the switch's filter has no ids
    void (() => switchAdminTvChannels(true, { ids: ["ch-1"] }, 1));
  });
});
