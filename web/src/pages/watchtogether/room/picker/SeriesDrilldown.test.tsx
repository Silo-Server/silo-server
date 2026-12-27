import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { catalogKeys, settingsKeys } from "@/hooks/queries/keys";
import { SeriesDrilldown } from "./SeriesDrilldown";

afterEach(cleanup);

function renderPicker(numbers: number[]) {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  const series = { content_id: "show", type: "series", title: "Example" };
  client.setQueryData([...settingsKeys.all, "capabilities"], {});
  client.setQueryData(catalogKeys.itemDetail("show"), { ...series, season_count: 8 });
  client.setQueryData(catalogKeys.seriesSeasons("show"), {
    seasons: numbers.map((n) => ({ season_number: n, is_specials: n === 0 })),
  });
  for (const n of numbers) {
    client.setQueryData(catalogKeys.seasonEpisodes("show", n), { episodes: [] });
  }
  render(
    <QueryClientProvider client={client}>
      <SeriesDrilldown
        series={series}
        members={[]}
        memberStates={new Map()}
        onEpisodeIds={vi.fn()}
        actionLabel="Pick"
        onPick={vi.fn()}
        onClose={vi.fn()}
      />
    </QueryClientProvider>,
  );
}

it("counts only numbered seasons in the library and keeps Specials selectable", () => {
  renderPicker([0, 3]);
  expect(screen.getByText("1 season")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Specials" }));
  expect(screen.getByRole("button", { name: "Specials", pressed: true })).toBeInTheDocument();
});

it("omits the season count when only Specials are available", () => {
  renderPicker([0]);
  expect(screen.getByRole("button", { name: "Specials", pressed: true })).toBeInTheDocument();
  expect(screen.queryByText(/\d+ seasons?/i)).not.toBeInTheDocument();
});
