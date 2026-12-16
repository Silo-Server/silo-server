import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { buildPrePlaySubtitleCandidates } from "@/pages/ItemDetail/components/prePlaySelection";
import { itemKeys } from "./keys";
import { useWatchDetail } from "./items";

const mocks = vi.hoisted(() => ({ v2: vi.fn(), capture: vi.fn(), active: vi.fn() }));
vi.mock("@/api/v2/request", () => ({ v2: mocks.v2 }));

vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  captureProfileRequestContext: mocks.capture,
  isCapturedProfileAuthorityActive: mocks.active,
}));
import {
  uploadSubtitle,
  detectSubtitleLanguage,
  downloadSubtitle,
  fetchDownloadedSubtitles,
  useSetSubtitlePreference,
} from "./subtitles";

afterEach(() => mocks.v2.mockReset());

it.each(["not-numeric", "9007199254740993", "0", "-1"])(
  "refuses to silently coerce stored ID %s into a different track",
  async (id) => {
    mocks.v2.mockResolvedValue({ subtitles: [{ id, media_file_id: "42" }] });
    await expect(fetchDownloadedSubtitles(42)).rejects.toThrow("Unsupported subtitle identifier");
  },
);

const selected = {
  media_file_id: 42,
  provider: "example",
  subtitle_id: "opaque",
  language: "en",
  release_name: "Synthetic",
  format: "srt",
  score: 80,
  hearing_impaired: false,
};
it("downloads once with captured authority and refuses stale decoded completion", async () => {
  const snapshot = { profileId: "p-owner", accessToken: "synthetic" };
  mocks.capture.mockReturnValue(snapshot);
  mocks.active.mockReturnValue(true);
  mocks.v2.mockResolvedValue({ subtitle: { id: "7", media_file_id: "42" } });
  expect(await downloadSubtitle(selected)).toEqual({ subtitle: { id: 7, media_file_id: 42 } });
  expect(mocks.v2).toHaveBeenCalledWith("POST /api/v2/subtitles/download", {
    body: {
      media_file_id: "42",
      provider: "example",
      subtitle_id: "opaque",
      language: "en",
      release_name: "Synthetic",
      score: 80,
      hearing_impaired: false,
    },
    profileContext: snapshot,
    retryAuthentication: false,
    signal: undefined,
  });
  mocks.active.mockReturnValue(false);
  await expect(downloadSubtitle(selected)).rejects.toThrow();
});
it("does not repeat an uncertain download or coerce a different returned file", async () => {
  mocks.capture.mockReturnValue({ profileId: "p-owner" });
  mocks.active.mockReturnValue(true);
  mocks.v2.mockRejectedValue(new Error("lost response"));
  await expect(downloadSubtitle(selected)).rejects.toThrow("lost response");
  expect(mocks.v2).toHaveBeenCalledTimes(1);
  mocks.v2.mockResolvedValue({ subtitle: { id: "7", media_file_id: "43" } });
  await expect(downloadSubtitle(selected)).rejects.toThrow("Unsupported subtitle identifier");
});

it("uploads one captured multipart intent and keeps detection non-persistent", async () => {
  const snapshot = { profileId: "p-owner", accessToken: "synthetic" };
  mocks.capture.mockReturnValue(snapshot);
  mocks.active.mockReturnValue(true);
  const file = new File(["synthetic"], "synthetic.en.srt");
  mocks.v2.mockResolvedValue({ subtitle: { id: "7", media_file_id: "42" } });
  await uploadSubtitle({ media_file_id: 42, file, language: "fr", language_override: true });
  expect(mocks.v2).toHaveBeenLastCalledWith("POST /api/v2/subtitles/upload", {
    form: {
      media_file_id: "42",
      file,
      language: "fr",
      language_override: "true",
      release_name: undefined,
      hearing_impaired: "false",
    },
    profileContext: snapshot,
    retryAuthentication: false,
    signal: undefined,
  });
  mocks.v2.mockResolvedValue({ language: "en", source: "filename" });
  expect(await detectSubtitleLanguage(file, "fr")).toEqual({ language: "en", source: "filename" });
  expect(mocks.v2).toHaveBeenLastCalledWith("POST /api/v2/subtitles/detect-language", {
    form: { file, language: "fr" },
    profileContext: snapshot,
    signal: undefined,
  });
  mocks.active.mockReturnValue(false);
  await expect(detectSubtitleLanguage(file)).rejects.toThrow();
});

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

it.each(["prefetched", "playing", "loading"])(
  "refreshes the cleared series language for a %s episode",
  async (state) => {
    mocks.capture.mockReturnValue({ profileId: "p-owner" });
    const client = new QueryClient();
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const key = itemKeys.watchDetail("episode-2", 7);
    if (state === "loading") {
      // Play started a read just before the save completed.
      mocks.v2.mockReturnValueOnce(new Promise(() => {}));
    } else {
      client.setQueryData(key, { series_id: "series", effective_subtitle_language: "es" });
    }
    const useEpisode = () => useWatchDetail("episode-2", 7);
    const playing = state === "prefetched" ? null : renderHook(useEpisode, { wrapper });
    const { result } = renderHook(useSetSubtitlePreference, { wrapper });
    mocks.v2.mockResolvedValueOnce(undefined).mockResolvedValue({
      content_id: "episode-2",
      series_id: "series",
      versions: [],
      subtitles: [],
      effective_subtitle_language: "fr",
    });
    await result.current.mutateAsync({
      prefId: "series",
      selection: {
        source: "external",
        language: "unknown",
        codec: "srt",
        label: "",
        track_index: 3,
      },
    });

    if (playing) {
      await waitFor(() =>
        expect(playing.result.current.data?.effective_subtitle_language).toBe("fr"),
      );
      playing.unmount();
    }
    // Play can start with cached data even while a stale query refetches.
    const watch = renderHook(useEpisode, { wrapper });
    expect(watch.result.current.data?.effective_subtitle_language).not.toBe("es");
    await waitFor(() => expect(watch.result.current.data?.effective_subtitle_language).toBe("fr"));
  },
);
