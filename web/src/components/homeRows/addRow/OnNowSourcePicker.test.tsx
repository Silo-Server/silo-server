import { fireEvent, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { stubRadixDom } from "@/pages/adminPage.test-support";
import {
  cleanupLiveTVHarness,
  renderLiveTV,
  resetLiveTVHarness,
  server,
} from "@/pages/tv/LiveTV.test-support";

import { OnNowSourcePicker } from "./OnNowSourcePicker";

vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("@/pages/tv/LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("@/pages/tv/LiveTV.test-support")).currentProfileMock(),
);
// Every TV collection, as an administrator lists them, one no profile gets by default among them.
vi.mock("@/api/v2/adminTv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminTv")>()),
  listAdminTvCollections: async () => [
    { id: "col-1", name: "Movies" },
    { id: "col-kids", name: "Kids only" },
  ],
}));
// Two live sources' groups as an administrator lists them, one shared and the
// channels in no group among them; held until a test lets them go.
const sourceGroups = vi.hoisted(() => ({ release: () => {}, held: false }));
vi.mock("@/api/v2/adminTvLive", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminTvLive")>()),
  listAdminTvSources: async () => [{ id: "src-1" }, { id: "src-2" }],
  listAdminTvSourceGroups: async (id: string, { cursor }: { cursor?: string }) => {
    if (sourceGroups.held) await new Promise<void>((resolve) => (sourceGroups.release = resolve));
    if (id === "src-2" && cursor === "next")
      return { items: [{ name: "Sport", channel_count: 1 }] };
    const names = id === "src-1" ? ["Local News", ""] : ["Local News", "Late Movies"];
    return {
      items: names.map((name) => ({ name, channel_count: 3 })),
      nextCursor: id === "src-2" ? "next" : undefined,
    };
  },
}));
vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({
    accessToken: "test",
    authContextVersion: 1,
    serverOrigin: "",
    profileId: "owner",
    profileToken: null,
  }),
}));

beforeEach(() => {
  resetLiveTVHarness();
  sourceGroups.held = false;
  stubRadixDom();
  server.groups = [
    { name: "News", channel_count: 4 },
    { name: "Sport", channel_count: 2 },
  ];
});
afterEach(cleanupLiveTVHarness);

describe("the channels an On Now row shows", () => {
  it("starts on the favorites, and a group is picked from the profile's groups", async () => {
    const seen: Record<string, unknown>[] = [];
    function Form() {
      const [config, setConfig] = useState<Record<string, unknown>>({ source: "favorites" });
      return (
        <OnNowSourcePicker
          config={config}
          surface="profile"
          onChange={(next) => {
            seen.push(next);
            setConfig(next);
          }}
        />
      );
    }
    renderLiveTV(<Form />, "/");
    expect(screen.getByRole("radio", { name: "Favorite channels" })).toBeChecked();
    expect(screen.queryByRole("combobox")).toBeNull();

    fireEvent.click(screen.getByRole("radio", { name: "A group of channels" }));
    expect(seen.at(-1)).toEqual({ source: "group" });
    const groupBox = await screen.findByRole("combobox", { name: "Group" });
    await waitFor(() => expect(groupBox).toBeEnabled());
    fireEvent.click(groupBox);
    fireEvent.click(await screen.findByRole("option", { name: "Sport" }));
    expect(seen.at(-1)).toEqual({ source: "group", group: "Sport" });
  });

  it("says when live TV is off for the profile", async () => {
    server.allowed = false;
    renderLiveTV(
      <OnNowSourcePicker config={{ source: "favorites" }} surface="profile" onChange={() => {}} />,
      "/",
    );
    expect(
      await screen.findByText("Live is off or unavailable to this profile, so this row is empty."),
    ).toBeInTheDocument();
  });

  it("says when no channel is in a group, and names a saved group no longer listed", async () => {
    server.groups = [];
    renderLiveTV(
      <OnNowSourcePicker
        config={{ source: "group", group: "Gone" }}
        surface="profile"
        onChange={() => {}}
      />,
      "/",
    );
    expect(await screen.findByText("None of your channels belong to a group.")).toBeInTheDocument();
    fireEvent.click(await screen.findByRole("combobox", { name: "Group" }));
    expect(await screen.findByRole("option", { name: "No longer available" })).toBeInTheDocument();
  });

  it("lists every TV collection to an administrator", async () => {
    renderLiveTV(
      <OnNowSourcePicker config={{ source: "collection" }} surface="admin" onChange={() => {}} />,
      "/",
    );
    const collectionBox = await screen.findByRole("combobox", { name: "TV collection" });
    await waitFor(() => expect(collectionBox).toBeEnabled());
    fireEvent.click(collectionBox);
    expect(await screen.findByRole("option", { name: "Kids only" })).toBeInTheDocument();
  });
  it("lists every source's groups to an administrator, not the ones their own profile is shown", async () => {
    renderLiveTV(
      <OnNowSourcePicker config={{ source: "group" }} surface="admin" onChange={() => {}} />,
      "/",
    );
    const groupBox = await screen.findByRole("combobox", { name: "Group" });
    await waitFor(() => expect(groupBox).toBeEnabled());
    fireEvent.click(groupBox);
    const options = (await screen.findAllByRole("option")).map((option) => option.textContent);
    expect(options).toEqual(["Late Movies", "Local News"]);
    fireEvent.keyDown(screen.getByRole("listbox"), { key: "Escape" });
    fireEvent.click(await screen.findByRole("button", { name: "Next page" }));
    await waitFor(() => expect(groupBox).toBeEnabled());
    fireEvent.click(groupBox);
    expect(await screen.findByRole("option", { name: "Sport" })).toBeInTheDocument();
  });

  it("does not call a saved group gone while the groups are read", async () => {
    sourceGroups.held = true;
    renderLiveTV(
      <OnNowSourcePicker
        config={{ source: "group", group: "Late Movies" }}
        surface="admin"
        onChange={() => {}}
      />,
      "/",
    );
    const groupBox = await screen.findByRole("combobox", { name: "Group" });
    expect(groupBox).toHaveTextContent("Loading…");
    expect(groupBox).not.toHaveTextContent("No longer available");
    sourceGroups.held = false;
    sourceGroups.release();
    await waitFor(() => expect(groupBox).toHaveTextContent("Late Movies"));
  });
});
