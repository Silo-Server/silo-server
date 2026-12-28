import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { buildPrePlaySubtitleCandidates } from "@/pages/ItemDetail/components/prePlaySelection";

const mocks = vi.hoisted(() => ({ v2: vi.fn(), capture: vi.fn(), active: vi.fn() }));
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  captureProfileRequestContext: mocks.capture,
  isCapturedProfileAuthorityActive: mocks.active,
}));
import { useCatchMeUp } from "@/pages/ItemDetail/components/useCatchMeUp";
import { useDownloadSubtitle, useSetSubtitlePreference, useUploadSubtitle } from "./subtitles";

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

it.each(["upload", "download"])(
  "offers Catch Me Up after the first text subtitle %s",
  async (source) => {
    mocks.capture.mockReturnValue({ profileId: "p-owner" });
    mocks.active.mockReturnValue(true);
    let added = false;
    mocks.v2.mockImplementation(async (operation: string) => {
      switch (operation) {
        case "GET /api/v2/capabilities/watch-companion":
          return { recaps: true };
        case "GET /api/v2/watch/{id}/companion":
          return {
            previously: { state: "empty", reason: "not_an_episode" },
            last_season: { state: "empty", reason: "not_an_episode" },
            so_far: added ? { state: "not_started" } : { state: "empty", reason: "no_subtitles" },
          };
        case `POST /api/v2/subtitles/${source}`:
          added = true;
          return { subtitle: { id: "1", media_file_id: "7" } };
        default:
          throw new Error(operation);
      }
    });
    const client = new QueryClient({
      defaultOptions: { queries: { staleTime: Infinity, retry: false } },
    });
    const { result } = renderHook(
      () => ({
        recap: useCatchMeUp({ type: "movie", content_id: "movie-a" }, 7),
        upload: useUploadSubtitle(),
        download: useDownloadSubtitle(),
      }),
      {
        wrapper: ({ children }: { children: ReactNode }) =>
          createElement(QueryClientProvider, { client }, children),
      },
    );
    await waitFor(() => expect(result.current.recap.read?.so_far?.state).toBe("empty"));
    expect(result.current.recap.available).toBe(false);

    const track = { media_file_id: 7, language: "en", hearing_impaired: false };
    await act(async () => {
      if (source === "upload") {
        await result.current.upload.mutateAsync({
          ...track,
          file: new File(["text"], "movie.srt"),
        });
      } else {
        await result.current.download.mutateAsync({
          ...track,
          provider: "test",
          subtitle_id: "a",
          release_name: "movie",
          format: "srt",
          score: 1,
        });
      }
    });

    await waitFor(() => expect(result.current.recap.available).toBe(true));
  },
);
