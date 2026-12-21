import { createRef } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { WatchHistoryStep } from "./IntroWatchHistoryStep";

// Step 2 of the introduction: what this profile may import from, and one
// action that leads to the page that does it.

const state = vi.hoisted(() => ({
  policy: undefined as unknown,
  sources: [] as { name: string; source_type: string }[],
  sourcesEnabled: [] as boolean[],
}));

vi.mock("@/hooks/queries/history-import", () => ({
  useHistoryImportPolicy: () => ({ data: state.policy }),
  useHistoryImportSources: (enabled: boolean) => {
    state.sourcesEnabled.push(enabled);
    return { data: enabled ? state.sources : undefined };
  },
}));

const policy = (overrides: Record<string, unknown>) => ({
  personal_imports: "own_servers",
  admin_sources_allowed: true,
  own_servers_allowed: true,
  watch_providers: [],
  ...overrides,
});

function renderStep(busy = false) {
  const onLeaveForImport = vi.fn();
  render(
    <WatchHistoryStep
      route="/settings/history-import"
      busy={busy}
      primaryRef={createRef<HTMLButtonElement>()}
      onLeaveForImport={onLeaveForImport}
    />,
  );
  return onLeaveForImport;
}

beforeEach(() => {
  state.policy = undefined;
  state.sources = [];
  state.sourcesEnabled = [];
});
afterEach(cleanup);

it("lists the admin's sources and the person's own server, and leads to the import page", () => {
  state.policy = policy({
    watch_providers: [{ key: "simkl", display_name: "Simkl", allowed: true }],
  });
  state.sources = [
    { name: "Family Plex", source_type: "plex" },
    { name: "Den Emby", source_type: "emby" },
    { name: "Old Jellyfin", source_type: "jellyfin" },
  ];
  const onLeave = renderStep();
  expect(screen.getByText("Family Plex")).toBeTruthy();
  expect(screen.getByText("Den Emby")).toBeTruthy();
  // A Jellyfin source has no personal path, as the server's offer counts.
  expect(screen.queryByText("Old Jellyfin")).toBeNull();
  expect(screen.getByText("Your own Plex, Emby or Jellyfin server")).toBeTruthy();
  // The import page doesn't connect watch services, so they aren't listed here.
  expect(screen.queryByText("Simkl")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Import my history" }));
  expect(onLeave).toHaveBeenCalledWith("/settings/history-import");
});

it("leads to Watch Providers when only watch services are left", () => {
  state.policy = policy({
    personal_imports: "admin_sources",
    own_servers_allowed: false,
    watch_providers: [
      { key: "simkl", display_name: "Simkl", allowed: true },
      { key: "mdblist", display_name: "MDBList", allowed: false },
    ],
  });
  const onLeave = renderStep();
  expect(screen.getByText("Simkl")).toBeTruthy();
  expect(screen.queryByText("MDBList")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Import my history" }));
  expect(onLeave).toHaveBeenCalledWith("/settings/watch-providers");
});

it("doesn't read the admin's sources when the policy doesn't allow them", () => {
  state.policy = policy({
    admin_sources_allowed: false,
    own_servers_allowed: false,
    personal_imports: "off",
  });
  renderStep();
  expect(state.sourcesEnabled.every((enabled) => !enabled)).toBe(true);
});

it("still offers the import page when the policy can't be read", () => {
  const onLeave = renderStep();
  expect(screen.queryByText("You can import from")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Import my history" }));
  expect(onLeave).toHaveBeenCalledWith("/settings/history-import");
});

it("disables its action while the sheet is writing", () => {
  const onLeave = renderStep(true);
  const button = screen.getByRole("button", { name: "Import my history" });
  expect((button as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(button);
  expect(onLeave).not.toHaveBeenCalled();
});
