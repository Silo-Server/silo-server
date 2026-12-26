import { afterEach, expect, it, vi } from "vitest";
import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setProfileToken,
  setRefreshToken,
} from "@/api/client";
import { deletePersonalChannel } from "./personalChannels";

afterEach(() => {
  vi.unstubAllGlobals();
  setAccessToken(null);
  setRefreshToken(null);
  setProfileId(null);
  setProfileToken(null);
});

it("keeps the confirmed profile and channel version through a session refresh on delete", async () => {
  setAccessToken("expired");
  setRefreshToken("refresh");
  setProfileId("owner");
  setProfileToken("pin");
  const profile = captureProfileRequestContext();
  const send = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValueOnce(
      Response.json({ access_token: "fresh", refresh_token: "next", expires_in: 3600 }),
    )
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", send);

  await deletePersonalChannel(profile, "pc_home", '"v1"');
  expect(send.mock.calls.at(-1)).toMatchObject([
    "/api/v2/tv/personal-channels/pc_home",
    {
      method: "DELETE",
      headers: {
        Authorization: "Bearer fresh",
        "X-Profile-Id": "owner",
        "X-Profile-Token": "pin",
        "If-Match": '"v1"',
      },
    },
  ]);
});
