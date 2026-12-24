/** The title page's marker editor saves only what was edited, to the file it loaded. */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { FileVersion } from "@/api/types";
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
  answerFeatures("manual_marker_reset_v1");
}

function answerFeatures(...features: string[]) {
  v2Recorder.answer("GET /api/v2/playback/capabilities", { features });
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
    answerFeatures();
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

  it("hands only the manual markers back, then reopens on what replaced them", async () => {
    answerMarkers();
    // The credits came from a provider, so they aren't the reset's to touch.
    const provided = { start_seconds: 100, end_seconds: 110, source: "online" };
    v2Recorder.answer("GET /api/v2/markers/files/{file_id}", {
      ...fileMarkers("2", 60),
      credits: provided,
    });
    renderEditor({ versions: [hd], defaultFileId: hd.file_id });

    await userEvent.click(await screen.findByRole("button", { name: "Use automatic markers" }));
    const confirm = within(await screen.findByRole("alertdialog"));
    await userEvent.click(confirm.getByRole("button", { name: "Use automatic markers" }));

    await waitFor(() => expect(v2Recorder.writes()).toHaveLength(1));
    expect(v2Recorder.writes()[0]).toMatchObject({
      path: "/api/v2/markers/files/2",
      body: { intro: { automatic: true } },
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // A provider fills the intro in after the reset answered.
    v2Recorder.answer("GET /api/v2/markers/files/{file_id}", fileMarkers("2", 90));
    await userEvent.click(screen.getByRole("button", { name: "Reopen" }));
    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:30");
  });

  it("offers no reset on a server that would refuse it", async () => {
    answerMarkers();
    answerFeatures("marker_segments_v1");
    renderEditor({ versions: [hd], defaultFileId: hd.file_id });

    expect(await screen.findByLabelText("Intro start")).toHaveValue("1:00");
    await waitFor(() =>
      expect(v2Recorder.callsOf("GET /api/v2/playback/capabilities")).toHaveLength(1),
    );
    expect(screen.queryByRole("button", { name: "Use automatic markers" })).toBeNull();
  });
});
