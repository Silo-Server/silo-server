import { act, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { markerDraftFromV2 } from "../marker-wire";
import type { MarkerDraft } from "../types";
import { useMarkerEditor } from "./useMarkerEditor";

const config: PlayerConfig = {
  apiBaseUrl: "https://player.example/api/v1",
  getAccessToken: () => "player-token",
  getProfileId: () => "profile",
  getProfileToken: () => "profile-token",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "device" }),
};
const wrapper = ({ children }: { children: ReactNode }) =>
  createElement(PlayerConfigProvider, { config, children });
afterEach(() => vi.unstubAllGlobals());

it("reports the provenance the save recorded, so a source line survives it", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(
      async () =>
        new Response(
          JSON.stringify({
            file_id: "42",
            intro: { start_seconds: 0, end_seconds: 70, source: "manual" },
            credits: {},
            recap: {},
            preview: {},
            marker_segments: [],
          }),
          { status: 200 },
        ),
    ),
  );
  const onSaved = vi.fn();
  const { result } = renderHook(
    () =>
      useMarkerEditor({
        fileId: 42,
        duration: 600,
        markers: { intro: null, credits: null, recap: null, preview: null },
        onSaved,
      }),
    { wrapper },
  );
  act(() => result.current.begin());
  act(() => {
    result.current.setEdge("intro", "start", 0);
    result.current.setEdge("intro", "end", 70);
  });
  await act(() => result.current.save());

  // Saving a range is what makes it an edited one; the draft cannot say so.
  expect(onSaved).toHaveBeenCalledWith({
    intro: { start: 0, end: 70, source: "manual" },
  });
});

it("reports only the kinds this save wrote", async () => {
  // An on-demand provider's credits are on screen and never saved, so the
  // response reports the stored row for a kind this save did not touch.
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(
      async () =>
        new Response(
          JSON.stringify({
            file_id: "42",
            intro: { start_seconds: 0, end_seconds: 70, source: "manual" },
            credits: { start_seconds: 480, end_seconds: 590, source: "scanner", confidence: 0.4 },
            recap: {},
            preview: {},
            marker_segments: [],
          }),
          { status: 200 },
        ),
    ),
  );
  const onSaved = vi.fn();
  const { result } = renderHook(
    () =>
      useMarkerEditor({
        fileId: 42,
        duration: 600,
        markers: { intro: null, credits: { start: 500, end: 580 }, recap: null, preview: null },
        onSaved,
      }),
    { wrapper },
  );
  act(() => result.current.begin());
  act(() => {
    result.current.setEdge("intro", "start", 0);
    result.current.setEdge("intro", "end", 70);
  });
  await act(() => result.current.save());

  // The host's patch reads an absent kind as unchanged, so the untouched —
  // possibly newer — credits must not appear here at all, not even as null.
  expect(onSaved).toHaveBeenCalledWith({ intro: { start: 0, end: 70, source: "manual" } });
  expect(onSaved.mock.calls[0]![0]).not.toHaveProperty("credits");
});

it("keeps a range bare when the response reports different bounds", () => {
  const draft: MarkerDraft = {
    intro: { start: 0, end: 70 },
    credits: null,
    recap: null,
    preview: null,
  };
  // The response describes the stored row, not the draft's range, so its
  // provenance is not lent to the range the player shows.
  const enriched = markerDraftFromV2(draft, {
    intro: { start_seconds: 0, end_seconds: 80, source: "scanner", confidence: 0.4 },
  });
  expect(enriched.intro).toEqual({ start: 0, end: 70 });
});
