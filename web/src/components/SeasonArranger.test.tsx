/**
 * The season arranger: a drag canceled with Escape ends like a drop, so the
 * seasons stop showing as drop targets, Escape in a season's name field
 * leaves the name as it was, and a failed save is reported as saved only when
 * the stored arrangement is the one sent.
 */
import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { toast } from "sonner";
import { describe, expect, it, vi } from "vitest";

import { SeasonArranger } from "@/components/SeasonArranger";
import type { CustomSeasons } from "@/hooks/queries/episodeOrder";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), {
    success: vi.fn(),
    error: vi.fn(),
    loading: vi.fn(),
    dismiss: vi.fn(),
  }),
}));
// jsdom lays nothing out, so the virtual list would mount no rows: mount them all.
vi.mock("@tanstack/react-virtual", () => ({
  useVirtualizer: ({ count }: { count: number }) => ({
    getTotalSize: () => count * 60,
    getVirtualItems: () =>
      Array.from({ length: count }, (_, index) => ({ key: index, index, start: index * 60 })),
    measureElement: () => {},
  }),
}));

installV2Recorder();
vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

const episode = (n: number) => ({
  key: `tvdb:${n}`,
  title: `Episode title ${n}`,
  provider_season: 1,
  provider_episode: n,
  placed_automatically: false,
});

const data = {
  etag: '"order#1"',
  saved: true,
  structure_provider: "tvdb",
  choice: { provider: "tvdb", order_id: "", file_order: "", layout: "custom" },
  seasons: [
    {
      number: 1,
      title: "",
      overview: "",
      provider_title: "First arc",
      provider_overview: "",
      episodes: [episode(1), episode(2)],
    },
    {
      number: 2,
      title: "",
      overview: "",
      provider_title: "Second arc",
      provider_overview: "",
      episodes: [episode(3)],
    },
    {
      number: 0,
      title: "",
      overview: "",
      provider_title: "Specials",
      provider_overview: "",
      episodes: [],
    },
  ],
  file_count: 0,
  matched_files: 0,
  unmatched_files: [],
  file_order_fits: [],
} as unknown as CustomSeasons & { etag: string };

const nextTask = () => act(() => new Promise((resolve) => setTimeout(resolve, 0)));

function show({
  onDirtyChange = () => {},
  dirtyFromStart = false,
}: { onDirtyChange?: (edited: boolean) => void; dirtyFromStart?: boolean } = {}) {
  v2Recorder.answer("GET /api/v2/admin/items/{id}/episode-order", {
    inherited: false,
    library_provider: "tvdb",
    order_name: "",
    choice: data.choice,
    providers: [],
  });
  render(
    <QueryClientProvider client={new QueryClient()}>
      <SeasonArranger
        contentId="series-1"
        title="The Show"
        data={data}
        dirtyFromStart={dirtyFromStart}
        hidden={false}
        busy={false}
        onDirtyChange={onDirtyChange}
        onStartOver={() => {}}
        onCancel={() => {}}
        onDone={() => {}}
      />
    </QueryClientProvider>,
  );
}

describe("SeasonArranger", () => {
  it("stops showing drop targets when a drag is canceled", async () => {
    show();
    const handle = await screen.findByRole("button", { name: "Drag Episode title 1" });
    const otherSeason = () =>
      screen.getByRole("button", { name: "Drag Season 2 · Second arc" }).closest("li")!;

    handle.focus();
    fireEvent.keyDown(handle, { key: " ", code: "Space" });
    await nextTask();
    // An episode drag marks the other seasons as places to drop it.
    expect(otherSeason().className).toContain("border-dashed");

    fireEvent.keyDown(handle, { key: "Escape", code: "Escape" });
    await nextTask();
    expect(otherSeason().className).not.toContain("border-dashed");
  });

  it("keeps a season's name when Escape leaves its name field", async () => {
    const user = userEvent.setup();
    const onDirtyChange = vi.fn();
    show({ onDirtyChange });
    const rename = (await screen.findAllByRole("button", { name: "Rename season" }))[0]!;

    await user.click(rename);
    // The name field opens focused in the row, beside the details' title field.
    expect(screen.getAllByPlaceholderText("First arc")).toHaveLength(2);
    await user.keyboard("Typed name{Escape}");

    expect(screen.getAllByPlaceholderText("First arc")).toHaveLength(1);
    expect(screen.queryByText(/Typed name/)).not.toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Rename season" })[0]).toHaveFocus();
    expect(onDirtyChange).not.toHaveBeenCalledWith(true);
  });
  it("does not take another admin's arrangement for a failed save", async () => {
    show({ dirtyFromStart: true });
    // The save never lands; meanwhile another admin stores an arrangement
    // from the same order, which moves the order's ETag to the same choice.
    v2Recorder.answer("PUT /api/v2/admin/items/{id}/custom-seasons", () => {
      v2Recorder.bump("/api/v2/admin/items/series-1/episode-order");
      throw new Error("network down");
    });
    v2Recorder.answer("GET /api/v2/admin/items/{id}/custom-seasons", {
      ...data,
      seasons: [{ ...data.seasons[0], episodes: [episode(1), episode(2), episode(3)] }],
    });

    await userEvent.click(await screen.findByRole("button", { name: "Save seasons" }));
    await vi.waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Couldn't save the episode order."),
    );
    expect(
      screen.queryByText("The episode order is saved, but renumbering didn't start."),
    ).toBeNull();
  });
});
