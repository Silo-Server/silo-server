/**
 * Edit Metadata for one season of a series with its own episode order: the
 * server refuses resetting the season alone, so Reset to Provider is off and
 * says why before anyone confirms it.
 */
import { render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import type { ItemDetail } from "@/api/types";
import EditMetadataDialog from "@/components/EditMetadataDialog";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/components/ImageSelectorTab", () => ({ default: () => null }));
vi.mock("@/components/MetadataTranslatePanel", () => ({ MetadataTranslatePanel: () => null }));

installV2Recorder();

const season = {
  content_id: "season-1",
  type: "season",
  title: "Season 1",
  series_id: "series-1",
  season_number: 1,
  locked_fields: [],
} as unknown as ItemDetail;

function show(inherited: boolean) {
  v2Recorder.answer("GET /api/v2/admin/items/{id}/episode-order", {
    inherited,
    library_provider: "tvdb",
    order_name: inherited ? "" : "DVD Order",
    choice: {
      provider: inherited ? "" : "tvdb",
      order_id: inherited ? "" : "dvd",
      file_order: "",
      layout: "seasons",
    },
    providers: [],
  });
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <EditMetadataDialog item={season} open onOpenChange={() => {}} />
    </QueryClientProvider>,
  );
}

describe("EditMetadataDialog", () => {
  it("turns off Reset to Provider for a season of a series with its own order", async () => {
    show(false);

    expect(
      await screen.findByText(/This series uses its own episode order, so Reset to Provider/),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Reset to Provider" })).toBeDisabled();
    expect(v2Recorder.callsOf("GET /api/v2/admin/items/{id}/episode-order")[0]?.path).toBe(
      "/api/v2/admin/items/series-1/episode-order",
    );
  });

  it("keeps Reset to Provider for a season of a series that follows its library", async () => {
    show(true);

    const reset = screen.getByRole("button", { name: "Reset to Provider" });
    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("GET /api/v2/admin/items/{id}/episode-order")).toHaveLength(1),
    );
    expect(reset).toBeEnabled();
    expect(screen.queryByText(/uses its own episode order/)).not.toBeInTheDocument();
  });
});
