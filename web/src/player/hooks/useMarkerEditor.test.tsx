import { act, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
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
            intro: { start_seconds: 0, end_seconds: 70, source: "manual", provider: null },
            credits: { start_seconds: null, end_seconds: null },
            recap: { start_seconds: null, end_seconds: null },
            preview: { start_seconds: null, end_seconds: null },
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
    recap: null,
    credits: null,
    preview: null,
  });
});
