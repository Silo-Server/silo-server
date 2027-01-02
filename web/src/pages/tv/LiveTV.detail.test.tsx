import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  card,
  channel,
  cleanupLiveTVHarness,
  lineup,
  MINUTE,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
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

// jsdom lays nothing out: a paragraph is four lines high, and its text is
// as tall as `tall` says (a line for every 60 characters unless a test says otherwise).
let tall: (text: string) => number;
const layout = {
  scrollHeight: Object.getOwnPropertyDescriptor(Element.prototype, "scrollHeight")!,
  clientHeight: Object.getOwnPropertyDescriptor(Element.prototype, "clientHeight")!,
};
beforeEach(() => {
  resetLiveTVHarness();
  tall = (text) => Math.ceil(text.length / 60) * 20;
  Object.defineProperty(Element.prototype, "clientHeight", { configurable: true, get: () => 80 });
  Object.defineProperty(Element.prototype, "scrollHeight", {
    configurable: true,
    get(this: Element) {
      return tall(this.textContent ?? "");
    },
  });
});
afterEach(() => {
  cleanupLiveTVHarness();
  Object.defineProperty(Element.prototype, "scrollHeight", layout.scrollHeight);
  Object.defineProperty(Element.prototype, "clientHeight", layout.clientHeight);
});

const LONG =
  "The evening bulletin from the harbour studio, with the day's shipping, the tide tables and a look at tomorrow. " +
  "Tonight: the lighthouse keepers' reunion, a report from the fish market, and why the ferry is late again. ".repeat(
    3,
  );

/** A guide's own programme: no library item behind it, so no summary. */
function guideProgramme(over: Record<string, unknown> = {}) {
  const now = Date.now();
  const on = slot("Harbour Tonight", now - 10 * MINUTE, now + 50 * MINUTE);
  const program = {
    ...on.program,
    media_item_id: undefined,
    categories: ["News", "Local", "Weather", "Shipping"],
    kind: "news",
    is_live: true,
    ...over,
  };
  server.onNow = [
    [{ channel: channel("ch-9", "Harbour One", "9"), now: { program } }, ...lineup(now)],
  ];
  return program;
}
async function openDetails(title: string) {
  renderLiveTV(<LiveTV />);
  fireEvent.click(within(await card(title)).getByRole("button", { name: `Details of ${title}` }));
  return within(await screen.findByRole("dialog", { name: "Program details" }));
}

describe("a guide programme's details", () => {
  it("show its description, read when the details open, cut short with a way to the rest", async () => {
    const program = guideProgramme();
    server.programs.set(program.id, { ...program, description: LONG });
    const panel = await openDetails("Harbour Tonight");
    const text = await panel.findByText(/^The evening bulletin from the harbour studio/);
    expect(server.programReads).toEqual([program.id]);
    expect(text).toHaveClass("line-clamp-4");
    // A long address in a guide's text breaks where the panel ends.
    expect(text.className).toContain("[overflow-wrap:anywhere]");
    const more = await panel.findByRole("button", { name: "More" });
    expect(more).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(more);
    expect(text).not.toHaveClass("line-clamp-4");
    const less = panel.getByRole("button", { name: "Less" });
    expect(less).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(less);
    expect(text).toHaveClass("line-clamp-4");
  });

  it("show a short description whole, with nothing to press", async () => {
    const program = guideProgramme();
    server.programs.set(program.id, { ...program, description: "The day's shipping news." });
    const panel = await openDetails("Harbour Tonight");
    await panel.findByText("The day's shipping news.");
    await new Promise((resolve) => requestAnimationFrame(resolve));
    expect(panel.queryByRole("button", { name: "More" })).toBeNull();
  });

  it("go by what fits, not by how long the text is: a short text that runs past four lines has its More", async () => {
    // A script that takes more room, or a narrow panel: 90 characters, five lines.
    tall = () => 100;
    const program = guideProgramme();
    const short = "潮の時刻と明日の天気、港からの知らせを、ゆっくり読み上げます。";
    server.programs.set(program.id, { ...program, description: short });
    const panel = await openDetails("Harbour Tonight");
    await panel.findByText(short);
    expect(await panel.findByRole("button", { name: "More" })).toBeInTheDocument();
  });

  it("show each category once, and no empty one", async () => {
    guideProgramme({
      categories: ["News", " News ", "", "  ", "Local", "News", "Weather", "Shipping"],
      is_live: true,
    });
    const panel = await openDetails("Harbour Tonight");
    expect(panel.getAllByText("News")).toHaveLength(1);
    expect(panel.getByText("Local")).toBeInTheDocument();
    expect(panel.getByText("Weather")).toBeInTheDocument();
    expect(panel.queryByText("Shipping")).toBeNull();
    // Readable on its tinted ground: the label red, not the fill red.
    expect(panel.getByText("Live")).toHaveClass("text-destructive-label");
    expect(panel.getByText("Live")).not.toHaveClass("text-destructive");
  });

  it("show its categories as chips, three at most, and that it is live", async () => {
    guideProgramme();
    const panel = await openDetails("Harbour Tonight");
    for (const category of ["News", "Local", "Weather"])
      expect(panel.getByText(category)).toBeInTheDocument();
    expect(panel.queryByText("Shipping")).toBeNull();
    expect(panel.getByText("Live")).toBeInTheDocument();
  });

  it("name the program's kind in words beside its color, once, and nothing for a kind unknown", async () => {
    guideProgramme();
    const panel = await openDetails("Harbour Tonight");
    const kind = panel.getByTestId("program-kind");
    expect(kind).toHaveTextContent("News");
    expect(kind).toHaveAttribute("data-kind", "news");
    // Said as the kind, not again as a category.
    expect(panel.getAllByText("News")).toHaveLength(1);
    cleanup();
    guideProgramme({ categories: ["Local", "Weather"], kind: undefined });
    const other = await openDetails("Harbour Tonight");
    expect(other.queryByTestId("program-kind")).toBeNull();
  });

  it("say nothing of description, categories or live where the guide gave none", async () => {
    const program = guideProgramme({ categories: [], is_live: false });
    server.programs.set(program.id, program);
    const panel = await openDetails("Harbour Tonight");
    await waitFor(() => expect(server.programReads).toEqual([program.id]));
    expect(panel.queryByText("Live")).toBeNull();
    expect(panel.queryByRole("button", { name: "More" })).toBeNull();
    expect(panel.getByRole("link", { name: "Watch 9 Harbour One" })).toBeInTheDocument();
  });

  it("keep a library title's own overview and genres where its read adds nothing", async () => {
    const panel = await openDetails("The Glass Horizon");
    await waitFor(() => expect(server.programReads).toHaveLength(1));
    expect(
      panel.getByText("An orbital weather array records echoes from the future."),
    ).toBeInTheDocument();
    expect(panel.getByText("Science Fiction")).toBeInTheDocument();
    expect(panel.queryByTestId("program-credits")).toBeNull();
  });

  it("show a library title's whole description, cast and dates once its read has them", async () => {
    const read = vi.spyOn(server.programs, "get").mockReturnValue({
      description: "The whole description of the film.",
      credits: [{ role: "actor", name: "Ann Actor", character: "Captain Rowe" }],
      release_date: "2024-03-08",
    });
    const panel = await openDetails("The Glass Horizon");
    expect(await panel.findByText("The whole description of the film.")).toBeInTheDocument();
    expect(panel.getByText("Captain Rowe").closest("li")).toHaveTextContent(
      "Ann Actor Captain Rowe",
    );
    expect(panel.getByText("Released").nextSibling).toHaveTextContent("Mar 8, 2024");
    read.mockRestore();
  });

  it("give an episode's air date in place of the guide's year, and say it is a repeat", async () => {
    const program = guideProgramme({ kind: "series", year: 2008 });
    server.programs.set(program.id, { ...program, air_date: "2008-01-20", is_repeat: true });
    const panel = await openDetails("Harbour Tonight (2008)");
    expect((await panel.findByText("Aired")).nextSibling).toHaveTextContent("Jan 20, 2008");
    expect(panel.getByText("Repeat")).toBeInTheDocument();
    expect(panel.getByRole("heading", { name: "Harbour Tonight" })).toBeInTheDocument();
  });
});
