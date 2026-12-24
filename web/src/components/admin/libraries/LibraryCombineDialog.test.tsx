import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import type { Library } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";

import { LibraryCombineDialog } from "./LibraryCombineDialog";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
installV2Recorder();

const PREVIEW = "GET /api/v2/libraries/{id}/combine";
const COMBINE = "POST /api/v2/libraries/{id}/combine";

const library = (id: number, name: string, format: "audiobook" | "ebook") =>
  ({ id, name, type: "books", book_formats: [format], paths: ["/media"] }) as Library;
const libraries = [library(4, "Audiobooks", "audiobook"), library(5, "Ebooks", "ebook")];

const side = (id: string, name: string) => ({
  id,
  name,
  paths: ["/media"],
  book_formats: ["audiobook"],
  enabled: true,
  books: 1,
  audiobooks: 1,
  ebooks: 0,
});
const preview = (revision: string, consequences: object[] = []) => ({
  target: side("5", "Ebooks"),
  source: side("4", "Audiobooks"),
  book_formats: ["audiobook", "ebook"],
  consequences,
  revision,
  interrupted: false,
});

/** Opens the dialog for Audiobooks, keeps Ebooks, and shows the preview. */
async function openPreview(onClose = vi.fn()) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <LibraryCombineDialog
        request={{ library: libraries[0]!, opener: null }}
        libraries={libraries}
        onClose={onClose}
      />
    </QueryClientProvider>,
  );
  const stays = screen.getByRole("radiogroup", { name: "Library that stays" });
  fireEvent.click(stays.querySelectorAll("button")[1]!);
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await screen.findByText("Nobody loses access.");
}

/** Starts once the button is ready, which takes a moment on purpose. */
async function start() {
  const button = screen.getByRole("button", { name: "Combine Into “Ebooks”" });
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
}

describe("LibraryCombineDialog", () => {
  // Combining can't be undone, so it may only start with what the admin has read.
  it("starts nothing with an outdated preview, and then starts with the new one", async () => {
    const onClose = vi.fn();
    const revisions = ["first", "second"];
    v2Recorder.answer(PREVIEW, () => preview(revisions.shift()!));
    v2Recorder.answer(COMBINE, (call: RecordedCall) => {
      if ((call.body as { revision: string }).revision === "second") {
        return { id: "job", kind: "combine_libraries", state: "queued", created_at: "" };
      }
      throw new V2ProblemError("combineLibraries", {
        type: "https://siloserver.org/docs/api/v2/problems/conflict",
        title: "Conflict",
        status: 409,
        detail: "",
        instance: "",
        errors: [{ location: "body.source_library_id", code: "preview_outdated", detail: "" }],
      });
    });
    await openPreview(onClose);
    await start();
    await screen.findByText(/Something changed since this preview/);
    expect(onClose).not.toHaveBeenCalled();
    await start();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(v2Recorder.callsOf(COMBINE).map(({ path, body }) => [path, body])).toEqual([
      ["/api/v2/libraries/5/combine", { source_library_id: "4", revision: "first" }],
      ["/api/v2/libraries/5/combine", { source_library_id: "4", revision: "second" }],
    ]);
  });

  it("shows a consequence it has no words for", async () => {
    v2Recorder.answer(PREVIEW, preview("r", [{ type: "something_new", count: 3 }]));
    await openPreview();
    fireEvent.click(screen.getByRole("button", { name: /Check Afterwards/ }));
    expect(screen.getByText("3 other changes")).toBeInTheDocument();
  });
});
