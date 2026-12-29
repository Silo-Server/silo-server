import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVOnNowItem, TVProgramKind } from "@/api/v2/tv";
import {
  card,
  cleanupLiveTVHarness,
  lineup,
  renderLiveTV,
  resetLiveTVHarness,
  server,
} from "./LiveTV.test-support";
import LiveTV from "./LiveTV";

vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

type Asked = { program_kind?: string; group?: string; collection_id?: string };
const onNowAsked = () => server.onNowQueries as Asked[];
const guideAsked = () => server.guideQueries as (Asked & { channel_id?: string })[];
const chips = () => within(screen.getByRole("group", { name: "Channels shown" }));
const viewButton = (name: string) =>
  within(screen.getByRole("group", { name: "View" })).getByRole("button", { name });
/** Opens the type menu, whatever it is set to, and picks from it. */
async function pickType(name: string) {
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: /^Program type/ }));
  await user.click(await screen.findByRole("menuitemradio", { name }));
}

/** The harness's channels, each with a program of its own kind on now. */
function typed(...kinds: TVProgramKind[]): TVOnNowItem[] {
  return lineup().map((item, index) =>
    item.now
      ? { ...item, now: { ...item.now, program: { ...item.now.program, kind: kinds[index] } } }
      : item,
  );
}

beforeEach(() => {
  resetLiveTVHarness();
  server.onNow = [typed("movie", "sports", "news")];
});
afterEach(() => {
  cleanupLiveTVHarness();
  vi.unstubAllGlobals();
});

describe("keeping the Live page to a type of program", () => {
  it("keeps On Now and the guide to the type picked, in both views, until All is pressed", async () => {
    renderLiveTV(<LiveTV />);
    await card("The Glass Horizon");
    await pickType("Movie");
    await waitFor(() => expect(onNowAsked().at(-1)).toMatchObject({ program_kind: "movie" }));
    expect(await card("The Glass Horizon")).toBeInTheDocument();
    // It is said without opening the menu, and All is no longer what is shown.
    expect(screen.getByRole("button", { name: "Program type: Movie" })).toBeVisible();
    expect(chips().getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "false");

    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() =>
      expect(
        guideAsked()
          .filter((query) => !query.channel_id)
          .at(-1),
      ).toMatchObject({
        program_kind: "movie",
      }),
    );
    fireEvent.click(chips().getByRole("button", { name: /^All/ }));
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Program type" })).toBeInTheDocument(),
    );
    expect(chips().getByRole("button", { name: /^All/ })).toHaveAttribute("aria-pressed", "true");
  });

  it("names the type on the one filter button a short screen has", async () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query.includes("max-height: 500px"),
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }));
    renderLiveTV(<LiveTV />, "/live?view=grid&type=news");
    expect(await screen.findByRole("button", { name: "Channels shown" })).toHaveTextContent("News");
  });

  it("says that nothing of the type is on, with a way back to every type", async () => {
    renderLiveTV(<LiveTV />, "/live?type=shopping");
    expect(await screen.findByText("Nothing of this type is on now")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "All types" }));
    expect(await card("The Glass Horizon")).toBeInTheDocument();
    expect(onNowAsked().at(-1)!.program_kind).toBeUndefined();
  });

  it("reads an address that names no type it knows as every type", async () => {
    renderLiveTV(<LiveTV />, "/live?type=opera");
    await card("The Glass Horizon");
    expect(onNowAsked().every((query) => query.program_kind === undefined)).toBe(true);
    expect(screen.getByRole("button", { name: "Program type" })).toBeInTheDocument();
  });
});
