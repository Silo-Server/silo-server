import { fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import type { ItemDetail } from "@/api/types";
import { EditMetadataPanel } from "@/components/EditMetadataDialog";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/components/ImageSelectorTab", () => ({ default: () => null }));
vi.mock("@/components/MetadataTranslatePanel", () => ({ MetadataTranslatePanel: () => null }));

installV2Recorder();

describe("EditMetadataPanel", () => {
  const movie = {
    content_id: "movie-1",
    type: "movie",
    title: "Arrival",
    overview: "Linguist meets visitors.",
    // The list this browser read. Another editor may have changed it since.
    locked_fields: [1, 14],
  } as unknown as ItemDetail;

  function showPanel() {
    v2Recorder.answer("PATCH /api/v2/admin/items/{id}/metadata", movie);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const panel = (item: ItemDetail) => (
      <QueryClientProvider client={client}>
        <EditMetadataPanel item={item} />
      </QueryClientProvider>
    );
    const { rerender } = render(panel(movie));
    return (item: ItemDetail) => rerender(panel(item));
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
      lock_fields: [1],
    });
  });

  it("saves only its own lock changes after toggles are put back and another editor changes both", async () => {
    const update = showPanel();
    fireEvent.change(screen.getByLabelText("Overview"), { target: { value: "New overview" } });
    for (const name of ["Lock Overview", "Lock Overview", "Lock Title", "Lock Title"]) {
      fireEvent.click(screen.getByRole("button", { name }));
    }
    update({ ...movie, locked_fields: [0, 14] });

    fireEvent.click(await screen.findByRole("button", { name: "Save Changes" }));

    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")).toHaveLength(1),
    );
    expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")[0]?.body).toEqual({
      overview: "New overview",
      lock_fields: [1],
    });
  });
});
