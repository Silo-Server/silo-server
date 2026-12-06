import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminIssueDetail } from "@/api/v2/adminIssues";
import { IssueSheet } from "./IssueSheet";

const state = vi.hoisted(() => ({
  issue: null as AdminIssueDetail | null,
  copyTextToClipboard: vi.fn(),
  toastSuccess: vi.fn(),
  toastError: vi.fn(),
}));

vi.mock("@/lib/clipboard", () => ({
  copyTextToClipboard: state.copyTextToClipboard,
}));

vi.mock("sonner", () => ({
  toast: {
    success: state.toastSuccess,
    error: state.toastError,
  },
}));

vi.mock("@/hooks/queries/admin/issues", () => ({
  useAdminIssue: (id?: string) => ({
    data: id && state.issue?.id === id ? state.issue : undefined,
    isError: false,
    error: null,
  }),
  useAdminIssueAction: () => ({
    mutate: vi.fn(),
    isPending: false,
  }),
  useDeleteAdminIssue: () => ({
    mutate: vi.fn(),
    isPending: false,
  }),
}));

function makeIssue(overrides: Partial<AdminIssueDetail> = {}): AdminIssueDetail {
  return {
    etag: '"issue:iss-1:1"',
    id: "iss-1",
    status: "open",
    category: "version",
    target: {
      kind: "movie",
      content_id: "mov-1",
      title: "In Your Dreams",
      year: 2025,
    },
    version: null as unknown as AdminIssueDetail["version"],
    report_count: 1,
    tracker: { state: "none", synced_at: null },
    resolved_at: null,
    created_at: "2026-11-30T22:15:00Z",
    updated_at: "2026-11-30T22:15:00Z",
    provider_ids: { tmdb: "12345", imdb: "tt1234567" },
    files: [
      {
        file_id: "10",
        file_path: "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv",
        library_name: "Movies",
        label: "2160p HDR · HEVC",
        hdr: true,
        file_size: 10 * 1024 * 1024 * 1024,
        present: true,
      },
    ],
    reports: [
      {
        id: "rep-1",
        user_id: "1",
        profile_id: "p1",
        reporter_name: "VALFAM",
        description: "Plays wrong movie. It plays a foreign film.",
        created_at: "2026-11-30T22:15:00Z",
      },
    ],
    activity: [],
    ...overrides,
  };
}

function renderSheet(id: string | null = "iss-1") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <IssueSheet id={id} onOpenChange={vi.fn()} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("IssueSheet", () => {
  beforeEach(() => {
    state.issue = makeIssue();
    state.copyTextToClipboard.mockReset().mockResolvedValue(undefined);
    state.toastSuccess.mockReset();
    state.toastError.mockReset();
  });

  afterEach(() => {
    cleanup();
  });

  it("shows year, external IDs, file path, and copies summary or path on click", async () => {
    renderSheet();

    expect(screen.getByRole("link", { name: "In Your Dreams (2025)" })).toHaveAttribute(
      "href",
      "/item/mov-1",
    );
    expect(screen.getByRole("link", { name: "Open TMDB (12345)" })).toHaveAttribute(
      "href",
      "https://www.themoviedb.org/movie/12345",
    );
    expect(screen.getByRole("link", { name: "Open IMDb (tt1234567)" })).toHaveAttribute(
      "href",
      "https://www.imdb.com/title/tt1234567",
    );
    expect(screen.getByText("Showing all current versions on disk.")).toBeVisible();
    expect(screen.getByText("2160p HDR · HEVC")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Copy summary" }));
    await waitFor(() => expect(state.copyTextToClipboard).toHaveBeenCalledTimes(1));
    const copiedSummary = state.copyTextToClipboard.mock.calls[0]?.[0] as string;
    expect(copiedSummary).toContain("In Your Dreams (2025) — Wrong version or edition");
    expect(copiedSummary).toContain(
      "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv",
    );
    expect(copiedSummary).toContain("Plays wrong movie. It plays a foreign film.");
    expect(state.toastSuccess).toHaveBeenCalledWith("Copied summary");

    fireEvent.click(
      screen.getByRole("button", { name: "Copy path for In.Your.Dreams.2025.2160p.mkv" }),
    );
    await waitFor(() => expect(state.copyTextToClipboard).toHaveBeenCalledTimes(2));
    expect(state.copyTextToClipboard).toHaveBeenLastCalledWith(
      "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv",
    );
    expect(state.toastSuccess).toHaveBeenCalledWith("Copied path");
  });

  it("shows Missing badge when a reported file is no longer in the library", () => {
    state.issue = makeIssue({
      version: { file_id: "10", label: "2160p HDR · HEVC", hdr: true },
      files: [
        {
          file_id: "10",
          file_path: "/media/movies/In Your Dreams (2025)/removed.mkv",
          label: "2160p HDR · HEVC",
          hdr: true,
          present: false,
        },
      ],
    });
    renderSheet();

    expect(screen.getByText("Missing")).toBeVisible();
    expect(screen.queryByText("Showing all current versions on disk.")).not.toBeInTheDocument();
  });

  it("shows folder paths for a series issue", async () => {
    state.issue = makeIssue({
      target: { kind: "series", content_id: "ser-1", title: "Severance", year: 2022 },
      files: undefined,
      folder_paths: ["/media/tv/Severance (2022)"],
    });
    renderSheet();

    expect(screen.getByText("Folder")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Copy path for Severance (2022)" }));
    await waitFor(() =>
      expect(state.copyTextToClipboard).toHaveBeenCalledWith("/media/tv/Severance (2022)"),
    );
  });

  it("copies issue link, item link, and file paths from the copy menu", async () => {
    const user = userEvent.setup();
    renderSheet();

    await user.click(screen.getByRole("button", { name: "More copy options" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy issue link" }));
    await waitFor(() =>
      expect(state.copyTextToClipboard).toHaveBeenLastCalledWith(
        `${window.location.origin}/admin/issues?issue=iss-1`,
      ),
    );
    expect(state.toastSuccess).toHaveBeenLastCalledWith("Copied issue link");

    await user.click(screen.getByRole("button", { name: "More copy options" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy item link" }));
    await waitFor(() =>
      expect(state.copyTextToClipboard).toHaveBeenLastCalledWith(
        `${window.location.origin}/item/mov-1`,
      ),
    );
    expect(state.toastSuccess).toHaveBeenLastCalledWith("Copied item link");

    await user.click(screen.getByRole("button", { name: "More copy options" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy file path" }));
    await waitFor(() =>
      expect(state.copyTextToClipboard).toHaveBeenLastCalledWith(
        "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv",
      ),
    );
    expect(state.toastSuccess).toHaveBeenLastCalledWith("Copied path");
  });
});
