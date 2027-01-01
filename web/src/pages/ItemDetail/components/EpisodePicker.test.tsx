import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { EpisodeListItem } from "@/api/types";
import EpisodePicker from "./EpisodePicker";

it("tells untitled episodes that share an air date apart in search results", () => {
  const episodes = Array.from(
    { length: 60 },
    (_, index) =>
      ({
        content_id: `episode-${index + 1}`,
        season_number: 1,
        episode_number: index + 1,
        title: `Episode ${index + 1}`,
        air_date: "2026-11-20",
      }) as EpisodeListItem,
  );
  render(
    <EpisodePicker
      episodes={episodes}
      slides={episodes}
      page={0}
      onSelect={vi.fn()}
      episodeLabels="air_date"
      onPage={vi.fn()}
      onTarget={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  fireEvent.change(screen.getByRole("searchbox"), { target: { value: "2026-11-20" } });
  expect(screen.getByRole("button", { name: /2026.*Episode 1$/ })).toBeTruthy();
  expect(screen.getByRole("button", { name: /2026.*Episode 2$/ })).toBeTruthy();
});
