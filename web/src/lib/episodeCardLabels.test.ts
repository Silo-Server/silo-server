import { afterEach, describe, expect, it } from "vitest";
import { createAppIntl, setAppIntl } from "@/i18n/format";
import { buildEpisodeCardLabels, episodeName, episodeOwnTitle } from "./episodeCardLabels";

afterEach(() => setAppIntl(createAppIntl("en", {})));

const card = {
  type: "episode",
  title: "Episode 2",
  series_title: "Paper Lanterns",
  season_number: 1,
  episode_number: 2,
};

describe("untitled episodes", () => {
  it.each([
    ["the server's default", 2, "Episode 2", undefined],
    ["a blank title", 2, "  ", undefined],
    ["a title naming another number", 2, "Episode 3", "Episode 3"],
    ["a title that starts the same", 1, "Episode 1: The Pier", "Episode 1: The Pier"],
    ["a title without an episode number", null, "Episode 2", "Episode 2"],
  ])("reads %s", (_name, number, title, own) => {
    expect(episodeOwnTitle(number, title)).toBe(own);
  });

  it("leaves the default title off a card, which keeps its code", () => {
    expect(buildEpisodeCardLabels(card)).toEqual({
      seriesTitle: "Paper Lanterns",
      episodeTitle: undefined,
      episodeCode: "S01E02",
    });
    expect(buildEpisodeCardLabels({ ...card, title: "Low Tide" })?.episodeTitle).toBe("Low Tide");
  });

  it("names an untitled episode in the app's language", () => {
    const german = createAppIntl("de", {
      "web.detail.episodes.numbered": [
        { type: 0, value: "Folge " },
        { type: 1, value: "episode" },
      ],
    });
    setAppIntl(german);
    const { series_title: _series, ...withoutSeries } = card;
    expect(buildEpisodeCardLabels(withoutSeries)?.seriesTitle).toBe("Folge 2");
    expect(episodeName(() => "unused", 2, "Low Tide")).toBe("Low Tide");
  });
});
