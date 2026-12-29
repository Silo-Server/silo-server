import { afterEach, describe, expect, it, vi } from "vitest";

import { t } from "@/i18n";
import type { PlayerConfig } from "./context/PlayerConfigContext";
import { PlayerFetchError } from "./player-fetch";
import { playerV2 } from "./player-v2";

const config: PlayerConfig = {
  apiBaseUrl: "/api/v2",
  getAccessToken: () => "token-1",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "web-player-device" }),
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("playerV2", () => {
  it("sends the player's credentials and the typed body to the v2 route", async () => {
    const fetchMock = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      playerV2(config, "PUT /api/v2/subtitle-prefs/{series_id}", {
        path: { series_id: "series/1" },
        body: { subtitle_track_index: -1, subtitle_mode: "off" },
      }),
    ).resolves.toBeUndefined();

    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v2/subtitle-prefs/series%2F1",
      expect.objectContaining({
        method: "PUT",
        body: JSON.stringify({ subtitle_track_index: -1, subtitle_mode: "off" }),
        headers: expect.objectContaining({
          Accept: "application/json",
          "Content-Type": "application/json",
          Authorization: "Bearer token-1",
          "X-Profile-Id": "profile-1",
          "X-Silo-Device-Id": "web-player-device",
        }),
      }),
    );
  });

  it("surfaces a validation problem's field details instead of its generic detail", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(
            JSON.stringify({
              type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
              title: "Validation failed",
              status: 422,
              detail: "The request did not pass validation; see errors.",
              errors: [
                {
                  location: "body",
                  code: "invalid",
                  detail:
                    "credits marker: credits must start at or after 32:30, in the end-credits window",
                },
              ],
            }),
            { status: 422, headers: { "Content-Type": "application/problem+json" } },
          ),
      ),
    );

    const failure = await playerV2(config, "PUT /api/v2/markers/files/{file_id}", {
      path: { file_id: "2" },
      body: { credits: { start_seconds: 94, end_seconds: 112 } },
    }).catch((err: unknown) => err);

    expect(failure).toMatchObject({
      status: 422,
      code: "validation_failed",
      message: "credits marker: credits must start at or after 32:30, in the end-credits window",
    });
  });

  // A reverse proxy answers with its own HTML page when the server is down or
  // misrouted; that page must never become text the player shows.
  const proxyPage = "<html><body><h1>502 Bad Gateway</h1><hr>nginx</body></html>";

  it("keeps a proxy's HTML error page out of the error message", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(proxyPage, {
            status: 502,
            statusText: "Bad Gateway",
            headers: { "Content-Type": "text/html" },
          }),
      ),
    );

    const failure = await playerV2(config, "PUT /api/v2/subtitle-prefs/{series_id}", {
      path: { series_id: "series-1" },
      body: { subtitle_track_index: 0 },
    }).catch((err: unknown) => err);

    expect(failure).toBeInstanceOf(PlayerFetchError);
    expect(failure).toMatchObject({
      status: 502,
      code: undefined,
      message: t("web.player.error.requestFailed"),
      rawBody: proxyPage,
    });
  });
});
