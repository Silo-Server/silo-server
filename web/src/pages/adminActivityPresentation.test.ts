// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { AdminSession } from "@/api/types";
import { loadTranslations } from "@/i18n/catalog";
import { createAppIntl, setAppIntl } from "@/i18n/format";
import { getAppLocale, setAppLocale } from "@/lib/appLocale";
import {
  formatSessionBitrate,
  getPlaybackSessionSubtitle,
  getPlaybackSessionTitle,
} from "./adminActivityPresentation";

it("keeps both Russian reference rates together", async () => {
  const messages = await loadTranslations("ru");
  const previousLocale = getAppLocale();
  setAppIntl(createAppIntl("ru", messages));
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
