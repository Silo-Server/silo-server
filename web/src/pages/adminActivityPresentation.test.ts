// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { AdminSession } from "@/api/types";
import { createAppIntl, setAppIntl } from "@/i18n/format";
import { getAppLocale, setAppLocale } from "@/lib/appLocale";
import {
  formatSessionBitrate,
  getPlaybackSessionSubtitle,
  getPlaybackSessionTitle,
  showsSessionRoutes,
} from "./adminActivityPresentation";

// CI checks out only the English catalogs, so the Russian unit is given here as
// ru.json spells it.
it("keeps both Russian reference rates together", () => {
  const previousLocale = getAppLocale();
  setAppIntl(
    createAppIntl("ru", {
      "web.common.format.bitrate.mbps": [
        { type: 1, value: "rate" },
        { type: 0, value: " Мбит/с" },
      ],
    }),
  );
  setAppLocale({
    language: "ru",
    catalog: "ru",
    formatLocale: "ru",
    localizedFormats: true,
    dir: "ltr",
  });
  try {
    expect([formatSessionBitrate(12_200), formatSessionBitrate(50_000)]).toEqual([
      "12,2\u00a0Мбит/\u2060с",
      "50,0\u00a0Мбит/\u2060с",
    ]);
  } finally {
    setAppIntl(createAppIntl("en", {}));
    setAppLocale(previousLocale);
  }
});

function makeSession(overrides: Partial<AdminSession> = {}): AdminSession {
  return {
    session_id: "s1",
    user_id: 1,
    username: "viewer",
    profile_id: "p1",
    media_file_id: 42,
    requested_media_file_id: 42,
    media_title: "8:00 A.M.",
    ...overrides,
  } as AdminSession;
}

const episode = {
  media_type: "episode",
  series_title: "The Pitt",
  season_number: 1,
  episode_number: 2,
} as const;

describe("playback session title", () => {
  it("leads an episode with its show and puts the episode underneath", () => {
    const session = makeSession(episode);
    expect(getPlaybackSessionTitle(session)).toBe("The Pitt");
    expect(getPlaybackSessionSubtitle(session)).toBe("S1E2 · 8:00 A.M.");
  });

  it("shows only the episode code when the episode has no title", () => {
    const session = makeSession({ ...episode, media_title: "" });
    expect(getPlaybackSessionTitle(session)).toBe("The Pitt");
    expect(getPlaybackSessionSubtitle(session)).toBe("S1E2");
  });

  it("keeps a movie's own title and gives it no subtitle", () => {
    const session = makeSession({ media_type: "movie", media_title: "Heat" });
    expect(getPlaybackSessionTitle(session)).toBe("Heat");
    expect(getPlaybackSessionSubtitle(session)).toBeNull();
  });
});

describe("route column", () => {
  const apiServed = {
    routing_workload: "direct_play",
    routing_execution: "none",
    routing_egress: "api",
  };
  const proxied = {
    routing_workload: "direct_play",
    routing_execution: "none",
    routing_egress: "proxy",
    routing_egress_node_id: 1,
    routing_egress_node_name: "proxy-1",
  };

  it("shows when the only stream goes through a proxy node", () => {
    expect(showsSessionRoutes([makeSession(proxied)])).toBe(true);
  });

  it("shows when the only stream transcodes on a transcode node", () => {
    const transcoded = {
      routing_workload: "video_transcode",
      routing_execution: "transcode",
      routing_execution_node_id: 2,
      routing_execution_node_name: "gpu-1",
      routing_egress: "api",
    };
    expect(showsSessionRoutes([makeSession(transcoded)])).toBe(true);
  });

  it("stays hidden when the API server serves every stream itself", () => {
    expect(
      showsSessionRoutes([makeSession(apiServed), makeSession({ ...apiServed, session_id: "s2" })]),
    ).toBe(false);
  });

  it("shows when different API servers serve the streams", () => {
    expect(
      showsSessionRoutes([
        makeSession({ ...apiServed, reporting_node: "api-1" }),
        makeSession({ ...apiServed, session_id: "s2", reporting_node: "api-2" }),
      ]),
    ).toBe(true);
  });
});
