import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { buildPrePlaySubtitleCandidates } from "@/pages/ItemDetail/components/prePlaySelection";

const mocks = vi.hoisted(() => ({ v2: vi.fn(), capture: vi.fn(), active: vi.fn() }));
vi.mock("@/api/v2/request", () => ({ v2: mocks.v2 }));

vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  captureProfileRequestContext: mocks.capture,
  isCapturedProfileAuthorityActive: mocks.active,
}));
import { useSetSubtitlePreference } from "./subtitles";

afterEach(() => mocks.v2.mockReset());

// The series' subtitle language takes only a language tag, so a pick of a
// track with none saves no language (#6131), while a tagged pick keeps its tag
// for the server to check. The signature spells "no language" as playback
// inventory and other clients do: empty, not the picker's "unknown". A track
// with no title, file name or language (what a member sees for an untagged
// sidecar) saves no label, which the player matches against its own label.
it("saves an untagged item-page pick with no subtitle language", async () => {
  mocks.capture.mockReturnValue({ profileId: "p-owner" });
  mocks.v2.mockResolvedValue(undefined);
  const { external } = buildPrePlaySubtitleCandidates(
    [
      { index: 2, language: "fr", codec: "srt", external: true, file_name: "Movie.fr.srt" },
      { index: 3, codec: "srt", external: true, file_name: "Movie.srt" },
      { index: 4, language: "zh-cmn", codec: "srt", external: true, file_name: "Movie.zh-cmn.srt" },
      { index: 5, codec: "srt", external: true },
    ],
    [],
  );
  const client = new QueryClient();
  const { result } = renderHook(useSetSubtitlePreference, {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  });

  for (const candidate of external) {
    await result.current.mutateAsync({ prefId: "movie-a", selection: candidate.selection });
  }

  const sent = mocks.v2.mock.calls.map(([, request]) => ({
    language: request.body.subtitle_language,
    signature: request.body.track_signature.language,
    label: request.body.track_signature.label,
  }));
  expect(sent).toEqual([
    { language: "fr", signature: "fr", label: "Movie.fr.srt" },
    { language: "", signature: "", label: "Movie.srt" },
    { language: "", signature: "", label: "" },
    { language: "zh-cmn", signature: "zh-cmn", label: "Movie.zh-cmn.srt" },
  ]);
});
