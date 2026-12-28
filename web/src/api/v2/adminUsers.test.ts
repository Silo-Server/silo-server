import { beforeEach, afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken, setProfileId, setProfileToken } from "@/api/client";
import { getAdminUser, impersonateAdminUser } from "./adminUsers";
function v2User(id: string, username: string) {
  return {
    id,
    username,
    email: `${username}@example.test`,
    role: "user",
    permissions: [],
    enabled: true,
    library_ids: null,
    max_playback_quality: null,
    max_streams: null,
    reserved_live_streams: 0,
    conditional_live_streams: null,
    live_stream_priority: 50,
    max_transcodes: null,
    transcode_allowed: null,
    audio_transcode_allowed: null,
    watch_party_guests_allowed: null,
    max_profiles: 5,
    download_allowed: null,
    download_transcode_allowed: null,
    requests_allowed: null,
    access_group_id: null,
    effective_policy: {
      library_ids: [],
      max_playback_quality: "",
      max_streams: 0,
      conditional_live_streams: -1,
      max_transcodes: 0,
      transcode_allowed: true,
      audio_transcode_allowed: false,
      watch_party_guests_allowed: false,
      download_allowed: true,
      download_transcode_allowed: false,
      requests_allowed: false,
      permissions: [],
    },
    created_at: "2026-01-02T03:04:05.678Z",
    updated_at: "2026-01-02T03:04:05.678Z",
    last_active_at: null,
  };
}

function response(body: unknown, status = 200, etag?: string) {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": status >= 400 ? "application/problem+json" : "application/json",
      ...(etag ? { ETag: etag } : {}),
    },
  });
}
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setRefreshToken("refresh");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => vi.unstubAllGlobals());
it.each([
  { name: "unrestricted", wire: null, expected: null },
  { name: "deny all", wire: [], expected: [] },
])("preserves $name effective library access", async ({ wire, expected }) => {
  const user = v2User("7", "Initial");
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValue(
    response(
      {
        ...user,
        effective_policy: { ...user.effective_policy, library_ids: wire },
      },
      200,
      '"current"',
    ),
  );
  vi.stubGlobal("fetch", fetch);
  const editor = await getAdminUser(7);
  expect(editor.user.effective_policy.library_ids).toEqual(expected);
});

it("discards an impersonation response when the acting profile changes in flight", async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => {
    finish = resolve;
  });
  const fetch = vi.fn<typeof globalThis.fetch>().mockReturnValue(pending);
  vi.stubGlobal("fetch", fetch);
  const result = impersonateAdminUser(7);
  setProfileId("other");
  finish(response({}));
  await expect(result).rejects.toThrow("changed");
  expect(fetch).toHaveBeenCalledTimes(1);
});
