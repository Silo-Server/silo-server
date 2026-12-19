/**
 * Edit Metadata for one season of a series with its own episode order: the
 * server refuses resetting the season alone, so Reset to Provider is off and
 * says why before anyone confirms it.
 */
import { fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import type { ItemDetail } from "@/api/types";
import EditMetadataDialog, { EditMetadataPanel } from "@/components/EditMetadataDialog";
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

describe("EditMetadataPanel", () => {
  const movie = {
    content_id: "movie-1",
    type: "movie",
    title: "Arrival",
    overview: "Linguist meets visitors.",
    locked_fields: [],
  } as unknown as ItemDetail;

  function showPanel() {
    v2Recorder.answer("PATCH /api/v2/admin/items/{id}/metadata", movie);
    render(
      <QueryClientProvider
        client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
      >
        <EditMetadataPanel item={movie} />
      </QueryClientProvider>,
    );
  }

  it("offers Save only after a change, and saves just that field with its lock", async () => {
    showPanel();
    expect(screen.queryByRole("button", { name: "Save Changes" })).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText("Overview"), { target: { value: "New overview" } });
    fireEvent.click(await screen.findByRole("button", { name: "Save Changes" }));

    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")).toHaveLength(1),
    );
    expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")[0]?.body).toEqual({
      overview: "New overview",
      locked_fields: [1],
    });
  });

  it("keeps unsaved edits when another section is opened", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { rerender } = render(
      <QueryClientProvider client={client}>
        <EditMetadataPanel item={movie} />
      </QueryClientProvider>,
    );
    fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Changed" } });
    rerender(
      <QueryClientProvider client={client}>
        <EditMetadataPanel item={movie} sectionRequest={{ section: "dates" }} />
      </QueryClientProvider>,
    );
    expect(await screen.findByRole("button", { name: "Save Changes" })).toBeInTheDocument();
    expect(screen.queryByLabelText("Title")).not.toBeInTheDocument();
  });

  it("Discard puts the item's values back and hides Save", async () => {
    showPanel();
    fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Changed" } });
    fireEvent.click(await screen.findByRole("button", { name: "Discard" }));

    expect(screen.getByLabelText("Title")).toHaveValue("Arrival");
    expect(screen.queryByRole("button", { name: "Save Changes" })).not.toBeInTheDocument();
    expect(v2Recorder.writes()).toHaveLength(0);
  });

  it("leaves out custom tags when the detail carries none for this viewer", () => {
    render(
      <QueryClientProvider client={new QueryClient()}>
        <EditMetadataPanel item={movie} sectionRequest={{ section: "tags" }} />
      </QueryClientProvider>,
    );
    expect(screen.getByLabelText("Genres")).toBeInTheDocument();
    expect(screen.queryByLabelText("Custom tags")).not.toBeInTheDocument();
    expect(v2Recorder.callsOf("GET /api/v2/catalog/custom-tags")).toHaveLength(0);
  });

  it("saves custom tags in stored form with no lock, offering the tags already in use", async () => {
    const curated = { ...movie, custom_tags: [] };
    v2Recorder.answer("GET /api/v2/catalog/custom-tags", {
      items: [
        { tag: "gore", title_count: 3 },
        { tag: "late night", title_count: 1 },
      ],
    });
    v2Recorder.answer("PATCH /api/v2/admin/items/{id}/metadata", curated);
    render(
      <QueryClientProvider
        client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
      >
        <EditMetadataPanel item={curated} sectionRequest={{ section: "tags" }} />
      </QueryClientProvider>,
    );
    const field = screen.getByLabelText("Custom tags");
    fireEvent.focus(field);
    expect((await screen.findAllByRole("option")).map((o) => o.textContent)).toEqual([
      "gore",
      "late night",
    ]);
    // Picking a suggestion adds it; typed text is added with Enter.
    fireEvent.change(field, { target: { value: "GO" } });
    fireEvent.click(screen.getByRole("option", { name: "gore" }));
    fireEvent.change(field, { target: { value: " Comfort   Food " } });
    fireEvent.keyDown(field, { key: "Enter" });
    fireEvent.change(field, { target: { value: "comfort food" } });
    fireEvent.keyDown(field, { key: "Enter" });
    fireEvent.click(await screen.findByRole("button", { name: "Save Changes" }));

    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")).toHaveLength(1),
    );
    expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")[0]?.body).toEqual({
      custom_tags: ["gore", "comfort food"],
    });
  });
});
