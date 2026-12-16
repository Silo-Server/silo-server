import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { createHarness } from "@/hooks/queries/settingsServer.test-support";
import type { PlayerConfig } from "../context/PlayerConfigContext";
import { SubtitleMenu } from "./SubtitleMenu";

const request = vi.hoisted(() => vi.fn());
vi.mock("../player-v2", () => ({ playerV2: request }));

const playerConfig: PlayerConfig = {
  apiBaseUrl: "",
  getAccessToken: () => null,
  getProfileId: () => null,
  getDeviceHeaders: () => ({}),
};

const firstResult = {
  id: "first",
  release_name: "Episode 1 subtitles",
  provider: "opensubtitles",
  language: "en",
  downloads: 0,
  score: 80,
};
const secondResult = { ...firstResult, id: "second", release_name: "Episode 2 subtitles" };

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

async function openSubtitleSearch() {
  const onRefreshSubtitles = vi.fn();
  const menu = (mediaFileId: number) => (
    <SubtitleMenu
      tracks={[]}
      activeIndex={null}
      onSelect={vi.fn()}
      delayMs={0}
      onDelayChange={vi.fn()}
      mediaFileId={mediaFileId}
      sessionId="same-session"
      playerConfig={playerConfig}
      onRefreshSubtitles={onRefreshSubtitles}
    />
  );
  const { wrapper } = createHarness();
  const { rerender } = render(menu(101), { wrapper });
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: /subtitles/i }));
  });
  fireEvent.click(screen.getByRole("menuitem", { name: "Add Subtitles…" }));
  return { switchEpisode: () => rerender(menu(102)), onRefreshSubtitles };
}

function search() {
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
}

beforeEach(() => {
  request.mockReset();
  request.mockResolvedValue({ enabled: true });
});

it("clears the previous file's results and warnings while keeping subtitle search open", async () => {
  const { switchEpisode, onRefreshSubtitles } = await openSubtitleSearch();
  request.mockResolvedValueOnce({ results: [firstResult], warnings: ["Episode 1 warning"] });
  search();
  await screen.findByRole("button", { name: /Episode 1 subtitles/ });
  expect(screen.getByText("Episode 1 warning")).toBeVisible();

  switchEpisode();
  expect(screen.getByRole("dialog")).toBeVisible();
  expect(screen.queryByRole("button", { name: /Episode 1 subtitles/ })).toBeNull();
  expect(screen.queryByText("Episode 1 warning")).toBeNull();

  request.mockResolvedValueOnce({ results: [secondResult] });
  search();
  const result = await screen.findByRole("button", { name: /Episode 2 subtitles/ });
  request.mockResolvedValueOnce(undefined);
  fireEvent.click(result);
  expect(request).toHaveBeenLastCalledWith(
    playerConfig,
    "POST /api/v2/subtitles/download",
    expect.objectContaining({
      body: expect.objectContaining({ media_file_id: "102", subtitle_id: secondResult.id }),
    }),
  );
  await waitFor(() => expect(onRefreshSubtitles).toHaveBeenCalledOnce());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("ignores a previous file's late search after the new file has results", async () => {
  const { switchEpisode } = await openSubtitleSearch();
  const oldSearch = deferred<{ results: (typeof firstResult)[]; warnings: string[] }>();
  request.mockReturnValueOnce(oldSearch.promise);
  search();

  switchEpisode();
  request.mockResolvedValueOnce({ results: [secondResult] });
  search();
  expect(request).toHaveBeenLastCalledWith(
    playerConfig,
    "POST /api/v2/subtitles/search",
    expect.objectContaining({ body: expect.objectContaining({ media_file_id: "102" }) }),
  );
  await screen.findByRole("button", { name: /Episode 2 subtitles/ });
  await act(() => oldSearch.resolve({ results: [firstResult], warnings: ["Episode 1 warning"] }));

  expect(screen.getByRole("button", { name: /Episode 2 subtitles/ })).toBeVisible();
  expect(screen.queryByRole("button", { name: /Episode 1 subtitles/ })).toBeNull();
  expect(screen.queryByText("Episode 1 warning")).toBeNull();
});

it("keeps a pending download tied to its file and ignores its late completion", async () => {
  const { switchEpisode, onRefreshSubtitles } = await openSubtitleSearch();
  request.mockResolvedValueOnce({ results: [firstResult] });
  search();
  const result = await screen.findByRole("button", { name: /Episode 1 subtitles/ });
  const oldDownload = deferred<undefined>();
  request.mockReturnValueOnce(oldDownload.promise);
  fireEvent.click(result);
  expect(request).toHaveBeenLastCalledWith(
    playerConfig,
    "POST /api/v2/subtitles/download",
    expect.objectContaining({
      body: expect.objectContaining({ media_file_id: "101", subtitle_id: firstResult.id }),
    }),
  );

  switchEpisode();
  await act(() => oldDownload.resolve(undefined));
  expect(screen.getByRole("dialog")).toBeVisible();
  expect(screen.queryByRole("button", { name: /Episode 1 subtitles/ })).toBeNull();
  expect(onRefreshSubtitles).not.toHaveBeenCalled();
});

it("does not carry a pending upload into the new file's dialog", async () => {
  const { switchEpisode, onRefreshSubtitles } = await openSubtitleSearch();
  const file = new File(["sample subtitles"], "episode-1.srt");
  request.mockResolvedValueOnce({ language: "en", source: "manual" });
  fireEvent.change(screen.getByRole("dialog").querySelector('input[type="file"]')!, {
    target: { files: [file] },
  });
  const uploadButton = screen.getByRole("button", { name: "Upload" });
  await waitFor(() => expect(uploadButton).toBeEnabled());
  const oldUpload = deferred<undefined>();
  request.mockReturnValueOnce(oldUpload.promise);
  fireEvent.click(uploadButton);
  expect(request).toHaveBeenLastCalledWith(
    playerConfig,
    "POST /api/v2/subtitles/upload",
    expect.objectContaining({ form: expect.objectContaining({ media_file_id: "101", file }) }),
  );

  switchEpisode();
  await act(() => oldUpload.resolve(undefined));
  expect(screen.getByRole("dialog")).toBeVisible();
  expect(screen.getByRole("button", { name: "Upload" })).toBeDisabled();
  expect(onRefreshSubtitles).not.toHaveBeenCalled();
});
