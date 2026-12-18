/**
 * The title page's marker editor edits one file's markers. With several
 * versions it names the version it edits, starts on the version the title page
 * plays, and loads and saves the file of the version the admin picks.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { toast } from "sonner";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { FileVersion, PlaybackVariant } from "@/api/types";
import { getFileMarkers } from "@/api/v2/markers";
import { itemKeys } from "@/hooks/queries/keys";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import { MarkerEditor } from "./MarkerEditor";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => true }));

installV2Recorder();

// Radix Select needs the pointer-capture and scroll APIs jsdom lacks.
beforeEach(() => {
  Object.defineProperties(Element.prototype, {
    hasPointerCapture: { configurable: true, value: () => false },
    setPointerCapture: { configurable: true, value: () => {} },
    releasePointerCapture: { configurable: true, value: () => {} },
    scrollIntoView: { configurable: true, value: () => {} },
  });
});

const empty = { source: null };
function fileMarkers(fileId: string, introStart: number | null) {
  return {
    file_id: fileId,
    intro:
      introStart == null
        ? empty
        : { start_seconds: introStart, end_seconds: introStart + 20, source: "manual" },
    recap: empty,
    credits: empty,
    preview: empty,
    marker_segments: [],
  };
}

function version(fileId: number, resolution: string, fileName: string): FileVersion {
  return {
    file_id: fileId,
    file_name: fileName,
    resolution,
    codec_video: "h264",
    codec_audio: "aac",
    hdr: false,
    container: "mkv",
    file_size: 0,
    duration: 120,
    bitrate: 0,
  };
}

const sd = version(1, "720p", "Movie (2020) - 720p.mkv");
const hd = version(2, "1080p", "Movie (2020) - 1080p.mkv");

function answerMarkers() {
  // File 1 holds an intro at 0:10, file 2 one at 1:00.
  v2Recorder.answer("GET /api/v2/markers/files/{file_id}", (call: RecordedCall) =>
    call.path.endsWith("/1") ? fileMarkers("1", 10) : fileMarkers("2", 60),
  );
  v2Recorder.answer("PUT /api/v2/markers/files/{file_id}", (call: RecordedCall) =>
    fileMarkers(call.path.split("/").pop() ?? "", 5),
  );
  v2Recorder.answer("GET /api/v2/admin/markers/files/{fileId}/history", { history: [] });
  answerCapabilities();
}

// Every editor asks whether the server can reset markers.
function answerCapabilities() {
  v2Recorder.answer("GET /api/v2/markers/capabilities", {
    state: "available",
    allowed: true,
    manual_reset: true,
  });
}

function renderEditor(props: Partial<Parameters<typeof MarkerEditor>[0]> = {}) {
  function Harness() {
    const [open, setOpen] = useState(true);
    return (
      <>
        <button onClick={() => setOpen(true)}>Reopen</button>
        <MarkerEditor itemId="movie" open={open} onOpenChange={setOpen} {...props} />
      </>
    );
  }
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <Harness />
    </QueryClientProvider>,
  );
  return client;
}

describe("MarkerEditor", () => {
  it("saves to the file it loaded when the item primary file changes", async () => {
    const fileId = "9007199254740993"; // One above the range of consecutive JS integers.
    v2Recorder.answer("GET /api/v2/markers/items/{item_id}", fileMarkers(fileId, 10));
    // The item endpoint would now resolve a different primary file.
    v2Recorder.answer("PUT /api/v2/markers/items/{item_id}", fileMarkers("2", 5));
    v2Recorder.answer("PUT /api/v2/markers/files/{file_id}", fileMarkers(fileId, 5));
    v2Recorder.answer("GET /api/v2/admin/markers/items/{id}/history", { history: [] });
    answerCapabilities();
    renderEditor();

    await userEvent.clear(await screen.findByLabelText("Intro start"));
    await userEvent.type(screen.getByLabelText("Intro start"), "0:05");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]).toMatchObject({
      path: `/api/v2/markers/files/${fileId}`,
      body: { intro: { start_seconds: 5, end_seconds: 30 } },
    });
    expect(v2Recorder.callsOf("PUT /api/v2/markers/items/{item_id}")).toHaveLength(0);
  });

  it("shows a cleared intro when a save finishes after the editor closes", async () => {
    const saved = fileMarkers("1", null);
    let finish: (value: unknown) => void = () => {};
    v2Recorder.answer("GET /api/v2/markers/items/{item_id}", fileMarkers("1", 10));
    v2Recorder.answer("GET /api/v2/admin/markers/items/{id}/history", { history: [] });
    v2Recorder.answer(
      "PUT /api/v2/markers/files/{file_id}",
      () => new Promise((resolve) => (finish = resolve)),
    );
    answerCapabilities();
    renderEditor();

    await userEvent.click(await screen.findByRole("button", { name: "Clear Intro" }));
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    vi.mocked(toast.success).mockClear();
    v2Recorder.answer("GET /api/v2/markers/items/{item_id}", saved);
    finish(saved);
    await waitFor(() => expect(toast.success).toHaveBeenCalled());

    await userEvent.click(screen.getByRole("button", { name: "Reopen" }));
    expect(await screen.findByLabelText("Intro start")).toHaveValue("");
  });

  it("edits the version the title page plays, and the one the admin picks", async () => {
    answerMarkers();
    renderEditor({ versions: [sd, hd], defaultFileId: hd.file_id });

    const picker = await screen.findByRole("combobox", { name: "Version" });
    expect(picker).toHaveTextContent("1080p");
    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:00");
    expect(screen.getByText("Movie (2020) - 1080p.mkv")).toBeInTheDocument();

    await userEvent.click(picker);
    await userEvent.click(await screen.findByRole("option", { name: /720p/ }));
    await waitFor(() => expect(screen.getByLabelText("Intro start")).toHaveValue("0:10"));

    await userEvent.clear(screen.getByLabelText("Intro start"));
    await userEvent.type(screen.getByLabelText("Intro start"), "0:05");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]).toMatchObject({
      path: "/api/v2/markers/files/1",
      body: { intro: { start_seconds: 5, end_seconds: 30 } },
    });
    expect(v2Recorder.callsOf("GET /api/v2/markers/items/{item_id}")).toHaveLength(0);
    const historyPaths = v2Recorder
      .callsOf("GET /api/v2/admin/markers/files/{fileId}/history")
      .map((c) => c.path);
    expect(new Set(historyPaths)).toEqual(
      new Set(["/api/v2/admin/markers/files/2/history", "/api/v2/admin/markers/files/1/history"]),
    );
  });

  it("keeps the version while a save is in flight", async () => {
    answerMarkers();
    let finish: (value: unknown) => void = () => {};
    v2Recorder.answer(
      "PUT /api/v2/markers/files/{file_id}",
      () => new Promise((resolve) => (finish = resolve)),
    );
    renderEditor({ versions: [sd, hd], defaultFileId: hd.file_id });

    await userEvent.clear(await screen.findByLabelText("Intro start"));
    await userEvent.type(screen.getByLabelText("Intro start"), "0:50");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(screen.getByRole("combobox", { name: "Version" })).toBeDisabled());
    finish(fileMarkers("2", 50));
    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]?.path).toBe("/api/v2/markers/files/2");
  });

  it("doesn't let a save from an earlier opening close the dialog", async () => {
    answerMarkers();
    let finish: (value: unknown) => void = () => {};
    v2Recorder.answer(
      "PUT /api/v2/markers/files/{file_id}",
      () => new Promise((resolve) => (finish = resolve)),
    );
    renderEditor({ versions: [sd, hd], defaultFileId: hd.file_id });

    await userEvent.clear(await screen.findByLabelText("Intro start"));
    await userEvent.type(screen.getByLabelText("Intro start"), "0:50");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await userEvent.click(screen.getByRole("button", { name: "Reopen", hidden: true }));
    expect(await screen.findByRole("button", { name: "Save" })).toBeEnabled();

    vi.mocked(toast.success).mockClear();
    finish(fileMarkers("2", 50));
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    await act(async () => {});
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  it("saves only the markers edited in the dialog when the markers refresh", async () => {
    answerMarkers();
    // The first read has no intro; a refresh brings one set elsewhere.
    let reads = 0;
    v2Recorder.answer("GET /api/v2/markers/files/{file_id}", () =>
      fileMarkers("2", reads++ === 0 ? null : 60),
    );
    const client = renderEditor({ versions: [hd], defaultFileId: hd.file_id });

    expect(await screen.findByLabelText("Intro start")).toHaveValue("");
    await act(() => client.refetchQueries());
    expect(reads).toBe(2);

    await userEvent.type(screen.getByLabelText("Credits / Outro start"), "1:30");
    await userEvent.type(screen.getByLabelText("Credits / Outro end"), "1:50");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]?.body).toEqual({
      credits: { start_seconds: 90, end_seconds: 110 },
    });
  });

  it("keeps unsaved edits while the markers refetch in the background", async () => {
    answerMarkers();
    // Opens on a fresh cached read, so this opening fetches nothing yet.
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await client.prefetchQuery({
      queryKey: itemKeys.fileMarkers("movie", "2"),
      queryFn: () => getFileMarkers("2"),
    });
    let finish: (value: unknown) => void = () => {};
    v2Recorder.answer(
      "GET /api/v2/markers/files/{file_id}",
      () => new Promise((resolve) => (finish = resolve)),
    );
    const editor = (versions: FileVersion[]) => (
      <QueryClientProvider client={client}>
        <MarkerEditor itemId="movie" open onOpenChange={() => {}} versions={versions} />
      </QueryClientProvider>
    );
    const { rerender } = render(editor([hd]));

    await userEvent.type(await screen.findByLabelText("Credits / Outro start"), "1:30");
    // A catalog event refetches the item's reads, and the title page passes
    // the refreshed versions while the markers are still loading.
    await act(async () => {
      void client.invalidateQueries({ queryKey: itemKeys.markers("movie") });
    });
    rerender(editor([{ ...hd }]));
    expect(screen.getByLabelText("Credits / Outro start")).toHaveValue("1:30");
    await act(async () => finish(fileMarkers("2", 60)));
    expect(screen.getByLabelText("Credits / Outro start")).toHaveValue("1:30");
  });

  it("hands a version's manual markers back to automatic detection", async () => {
    answerMarkers();
    v2Recorder.answer("POST /api/v2/markers/files/{file_id}/reset", fileMarkers("2", null));
    renderEditor({ versions: [sd, hd], defaultFileId: hd.file_id });

    await userEvent.click(await screen.findByRole("button", { name: "Use automatic markers" }));
    await userEvent.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Use automatic markers",
      }),
    );

    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]).toMatchObject({
      operation: "POST /api/v2/markers/files/{file_id}/reset",
      path: expect.stringMatching(/\/2\/reset$/),
    });
    expect(toast.success).toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // The provider fill after the reset places an intro at 1:30; the next opening
    // shows it rather than the markers cached before the reset.
    v2Recorder.answer("GET /api/v2/markers/files/{file_id}", fileMarkers("2", 90));
    await userEvent.click(screen.getByRole("button", { name: "Reopen" }));
    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:30");
  });

  it("offers automatic markers only when a marker was set or removed by hand", async () => {
    answerMarkers();
    v2Recorder.answer("GET /api/v2/markers/files/{file_id}", fileMarkers("2", null));
    renderEditor({ versions: [hd], defaultFileId: hd.file_id });

    expect(await screen.findByLabelText("Intro start")).toHaveValue("");
    expect(screen.queryByRole("button", { name: "Use automatic markers" })).toBeNull();
  });

  it.each([
    [
      "the server cannot reset them",
      () => {
        throw new Error("not found");
      },
    ],
    [
      "the server won't let this caller reset them",
      { state: "available", allowed: false, manual_reset: true },
    ],
  ])("offers no automatic markers when %s", async (_, capabilities) => {
    answerMarkers();
    v2Recorder.answer("GET /api/v2/markers/capabilities", capabilities);
    renderEditor({ versions: [hd], defaultFileId: hd.file_id });

    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:00");
    await act(async () => {});
    expect(screen.queryByRole("button", { name: "Use automatic markers" })).toBeNull();
  });

  it("starts on the part the title page resumes", async () => {
    answerMarkers();
    const part1 = version(1, "1080p", "Movie (2020) - cd1.mkv");
    const part2 = version(2, "1080p", "Movie (2020) - cd2.mkv");
    renderEditor({
      versions: [part1, part2],
      playbackVariants: [
        {
          variant_id: "v1",
          part_count: 2,
          parts: [
            { part_index: 1, versions: [part1] },
            { part_index: 2, versions: [part2] },
          ],
        } as PlaybackVariant,
      ],
      defaultFileId: part2.file_id,
    });

    expect(await screen.findByRole("combobox", { name: "Version" })).toHaveTextContent("cd2");
    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:00");
  });

  it("names the part of a split title", async () => {
    answerMarkers();
    // No file names: a viewer without curation rights doesn't get them.
    const part = (fileId: number, index: number): FileVersion => ({
      ...version(fileId, "1080p", ""),
      file_name: undefined,
      presentation_part_index: index,
      presentation_part_total: 2,
    });
    const part1 = part(1, 1);
    const part2 = part(2, 2);
    renderEditor({
      versions: [part1, part2],
      playbackVariants: [
        {
          variant_id: "v1",
          part_count: 2,
          parts: [
            { part_index: 1, versions: [part1] },
            { part_index: 2, versions: [part2] },
          ],
        } as PlaybackVariant,
      ],
      defaultFileId: part1.file_id,
    });

    await userEvent.click(await screen.findByRole("combobox", { name: "Version" }));
    const options = (await screen.findAllByRole("option")).map((o) => o.textContent);
    expect(options).toEqual(["1080p · H264 · AAC · Part 1", "1080p · H264 · AAC · Part 2"]);
  });

  it("tells apart two versions of the same quality", async () => {
    answerMarkers();
    // No file names: a viewer without curation rights doesn't get them.
    const big = { ...version(1, "1080p", ""), file_name: undefined, file_size: 4 * 1024 ** 3 };
    const small = { ...version(2, "1080p", ""), file_name: undefined, file_size: 2 * 1024 ** 3 };
    renderEditor({ versions: [big, small], defaultFileId: small.file_id });

    await userEvent.click(await screen.findByRole("combobox", { name: "Version" }));
    const options = (await screen.findAllByRole("option")).map((o) => o.textContent);
    expect(options).toEqual(["1080p · H264 · AAC · 4.0 GB", "1080p · H264 · AAC · 2.0 GB"]);
  });
});
