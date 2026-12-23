import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { MetadataActionDialogHost } from "./MediaItemMenu";

// The Edit Metadata chunk fails to load, the way a chunk from a previous deploy
// does once the server has moved on.
vi.mock("@/components/EditMetadataDialog", () => {
  throw new Error("Failed to fetch dynamically imported module");
});

vi.mock("@/components/admin/libraries/metadata/ItemMetadataDialog", () => {
  throw new Error("Failed to fetch dynamically imported module");
});

vi.mock("@/hooks/queries/catalogRead", () => ({
  useFreshCatalogItemDetail: (id: string) => ({
    item: { content_id: id, type: id === "book-1" ? "audiobook" : "movie", title: "Silo" },
    error: null,
  }),
}));

it.each([
  ["audiobook", "book-1", "The dialog could not be loaded.", "Reload Page"],
  ["movie", "movie-1", "Something went wrong", "Refresh Page"],
])(
  "keeps a failed %s dialog chunk inside the host and offers a reload",
  async (_type, contentId, message, reload) => {
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => undefined);
    try {
      render(
        <main>
          <p>page</p>
          <MetadataActionDialogHost action="edit" contentId={contentId} onClose={() => undefined} />
        </main>,
      );

      expect(await screen.findByText(message)).toBeInTheDocument();
      expect(screen.getByRole("button", { name: reload })).toBeInTheDocument();
      expect(screen.getByText("page")).toBeInTheDocument();
    } finally {
      consoleError.mockRestore();
    }
  },
);
