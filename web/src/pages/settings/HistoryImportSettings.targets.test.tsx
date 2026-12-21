import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeAll, expect, it, vi } from "vitest";

import HistoryImportSettings from "./HistoryImportSettings";

// A primary profile imports into any profile of the household except a
// child profile, which never imports on its own; an admin imports for it
// from Admin > History Import.

const idle = { isPending: false, error: null, mutateAsync: vi.fn() };
vi.mock("@/components/realtimeEventsContext", () => ({ useEventChannel: () => undefined }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1", name: "Main", is_primary: true } }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { role: "user" } }) }));
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({
    data: [
      { id: "p1", name: "Main", is_primary: true },
      { id: "p2", name: "Partner" },
      { id: "p3", name: "Sam", is_child: true },
    ],
  }),
}));
vi.mock("@/hooks/queries/history-import", () => ({
  useHistoryImportSources: () => ({ data: [], isLoading: false }),
  useHistoryImportRuns: () => ({ data: [] }),
  useHistoryImportRun: () => ({ data: undefined, error: null, refetch: vi.fn() }),
  useHistoryImportCapability: () => ({ data: undefined }),
  useHistoryImportPolicy: () => ({ data: undefined, isLoading: false }),
  useLoginEmbyConnect: () => idle,
  useCreateHistoryImportRun: () => idle,
}));

beforeAll(() => {
  // Radix Select measures and scrolls its list, which jsdom lacks.
  Element.prototype.scrollIntoView ??= () => undefined;
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.releasePointerCapture ??= () => undefined;
});
afterEach(cleanup);

it("offers every profile of the household but a child profile as an import target", () => {
  render(
    <MemoryRouter>
      <HistoryImportSettings />
    </MemoryRouter>,
  );
  const choice = screen.getByRole("combobox", { name: "Import into profile" });
  fireEvent.keyDown(choice, { key: "ArrowDown" });
  const options = screen.getAllByRole("option").map((option) => option.textContent);
  expect(options).toContain("Main");
  expect(options).toContain("Partner");
  expect(options).not.toContain("Sam");
});
