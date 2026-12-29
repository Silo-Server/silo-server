// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { TVGroup } from "@/api/v2/tv";

import { GroupPicker } from "./GroupPicker";

/** What was asked to be drawn, so a test can see the list is windowed. */
const drawn = { count: 0, scrolledTo: [] as number[] };
// jsdom gives the list no height: twelve rows are "in view", from where it was last scrolled to.
vi.mock("@tanstack/react-virtual", () => ({
  defaultRangeExtractor: (range: { startIndex: number; endIndex: number }) =>
    Array.from({ length: range.endIndex - range.startIndex + 1 }, (_, i) => range.startIndex + i),
  useVirtualizer: (options: {
    count: number;
    rangeExtractor: (range: {
      startIndex: number;
      endIndex: number;
      overscan: number;
      count: number;
    }) => number[];
  }) => {
    drawn.count = options.count;
    const from = Math.max(0, Math.min(options.count - 12, (drawn.scrolledTo.at(-1) ?? 0) - 5));
    const range = {
      startIndex: from,
      endIndex: Math.min(options.count - 1, from + 11),
      overscan: 0,
      count: options.count,
    };
    return {
      getVirtualItems: () =>
        options.rangeExtractor(range).map((index) => ({ index, key: index, start: index * 44 })),
      getTotalSize: () => options.count * 44,
      scrollToIndex: (index: number) => void drawn.scrolledTo.push(index),
    };
  },
}));

afterEach(() => {
  cleanup();
  drawn.scrolledTo = [];
});

const many = (count: number): TVGroup[] =>
  Array.from({ length: count }, (_, index) => ({
    name: `Group ${String(index + 1).padStart(4, "0")}`,
    channel_count: index + 1,
  }));
const some: TVGroup[] = [
  { name: "Documentaries", channel_count: 12 },
  { name: "Kids", channel_count: 3 },
  { name: "Local News", channel_count: 1 },
  { name: "News", channel_count: 1203 },
  { name: "Sports", channel_count: 48 },
];
const box = () => screen.getByRole("combobox", { name: "Find a group" });
const options = () => screen.getAllByRole("option");
/** An option as it is seen: its name and the count beside it, without the words a screen reader hears instead. */
const seen = (option: HTMLElement) => {
  const copy = option.cloneNode(true) as HTMLElement;
  copy.querySelectorAll(".sr-only").forEach((node) => node.remove());
  return copy.textContent;
};
const pointedAt = () => document.getElementById(box().getAttribute("aria-activedescendant")!)!;

describe("the picker of a lineup's groups", () => {
  it("lists each group with how many channels it holds, after All groups, and marks the one in use", () => {
    render(<GroupPicker groups={some} value=" News " onChoose={() => {}} />);
    expect(options().map(seen)).toEqual([
      "All groups",
      "Documentaries12",
      "Kids3",
      "Local News1",
      "News1,203",
      "Sports48",
    ]);
    expect(within(options()[4]!).getByText(/^1,?203 channels$/)).toBeInTheDocument();
    // The choice is held as the server reads a name: spacing aside, to the letter.
    expect(options().filter((option) => option.getAttribute("aria-selected") === "true")).toEqual([
      options()[4],
    ]);
    expect(pointedAt()).toBe(options()[4]);
    expect(drawn.scrolledTo[0]).toBe(4);
    cleanup();
    render(<GroupPicker groups={some} value={null} onChoose={() => {}} />);
    expect(options()[0]).toHaveAttribute("aria-selected", "true");
  });

  it("narrows as the viewer types, by every word and without regard to case, and says when nothing matches", () => {
    render(<GroupPicker groups={some} value={null} onChoose={() => {}} />);
    fireEvent.change(box(), { target: { value: "NEWS" } });
    expect(options().map(seen)).toEqual(["All groups", "Local News1", "News1,203"]);
    // The arrows start on the first match, not on All groups.
    expect(pointedAt()).toHaveTextContent("Local News");
    fireEvent.change(box(), { target: { value: "news loc" } });
    expect(options().map(seen)).toEqual(["All groups", "Local News1"]);
    fireEvent.change(box(), { target: { value: "zzz" } });
    expect(options()).toHaveLength(1);
    expect(screen.getByRole("status")).toHaveTextContent("No group has that name");
  });

  it("is worked from the keyboard with focus kept in the box", () => {
    const onChoose = vi.fn();
    render(<GroupPicker groups={some} value={null} onChoose={onChoose} />);
    expect(box()).toHaveFocus();
    fireEvent.keyDown(box(), { key: "ArrowDown" });
    fireEvent.keyDown(box(), { key: "ArrowDown" });
    expect(pointedAt()).toHaveTextContent("Kids");
    fireEvent.keyDown(box(), { key: "ArrowUp" });
    expect(pointedAt()).toHaveTextContent("Documentaries");
    fireEvent.keyDown(box(), { key: "End" });
    expect(pointedAt()).toHaveTextContent("Sports");
    fireEvent.keyDown(box(), { key: "ArrowDown" });
    expect(pointedAt()).toHaveTextContent("Sports");
    fireEvent.keyDown(box(), { key: "Enter" });
    expect(onChoose).toHaveBeenLastCalledWith("Sports");
    fireEvent.keyDown(box(), { key: "Home" });
    fireEvent.keyDown(box(), { key: "Enter" });
    expect(onChoose).toHaveBeenLastCalledWith(null);
    // Enter that confirms an input method's candidate is not a pick.
    fireEvent.keyDown(box(), { key: "Enter", isComposing: true });
    expect(onChoose).toHaveBeenCalledTimes(2);
  });

  it("picks on a press, with the name as the server wrote it", () => {
    const onChoose = vi.fn();
    render(<GroupPicker groups={some} value="News" onChoose={onChoose} />);
    fireEvent.click(screen.getByRole("option", { name: /Local News/ }));
    expect(onChoose).toHaveBeenLastCalledWith("Local News");
    fireEvent.click(screen.getByRole("option", { name: "All groups" }));
    expect(onChoose).toHaveBeenLastCalledWith(null);
  });

  it("draws only the rows in view of two thousand groups, with the one in use among them", () => {
    render(<GroupPicker groups={many(2000)} value="Group 1500" onChoose={() => {}} />);
    expect(drawn.count).toBe(2001);
    expect(options().length).toBeLessThan(30);
    expect(drawn.scrolledTo[0]).toBe(1500);
    expect(screen.getByRole("listbox", { name: "Groups" }).style.height).toBe(`${2001 * 44}px`);
    expect(options()[0]).toHaveAttribute("aria-setsize", "2001");
    // Typing reaches a group far down the list.
    fireEvent.change(box(), { target: { value: "0007" } });
    expect(options().map(seen)).toEqual(["All groups", "Group 00077"]);
  });

  it("reads a group's count as a count of channels, not as figures run into its name", () => {
    render(<GroupPicker groups={some} value={null} onChoose={() => {}} />);
    const news = options().find((option) => seen(option) === "News1,203")!;
    // The figures are for the eye only; the words are what is read out.
    expect(within(news).getByText("1,203")).toHaveAttribute("aria-hidden", "true");
    expect(within(news).getByText("1,203 channels")).toHaveClass("sr-only");
    expect(news.querySelector("[aria-label]")).toBeNull();
  });

  it("picks nothing on Enter when no group has the name typed", () => {
    const onChoose = vi.fn();
    render(<GroupPicker groups={some} value="News" onChoose={onChoose} />);
    fireEvent.change(box(), { target: { value: "newz" } });
    expect(screen.getByRole("status")).toHaveTextContent("No group has that name");
    fireEvent.keyDown(box(), { key: "Enter" });
    // A slip of the hand does not clear the group in use.
    expect(onChoose).not.toHaveBeenCalled();
  });
});

describe("the picker of a profile's collections and a lineup's groups", () => {
  const collections = [
    { id: "col-1", name: "Family", count: 4 },
    { id: "col-2", name: "Kids Picks", count: 2 },
  ];
  const both = (value: string | null, collection: string | null) => {
    const onChoose = vi.fn();
    const onChooseCollection = vi.fn();
    render(
      <GroupPicker
        groups={some}
        value={value}
        onChoose={onChoose}
        collections={{ items: collections, value: collection, onChoose: onChooseCollection }}
      />,
    );
    return { onChoose, onChooseCollection };
  };
  const find = () => screen.getByRole("combobox", { name: "Find a collection or group" });
  const pointed = () => document.getElementById(find().getAttribute("aria-activedescendant")!)!;

  it("lists the collections first, then the groups, each under its heading, after All channels", () => {
    both(null, "col-2");
    expect(screen.getByRole("listbox", { name: "Collections and groups" })).toBeInTheDocument();
    expect(options().map(seen)).toEqual([
      "All channels",
      "Family4",
      "Kids Picks2",
      "Documentaries12",
      "Kids3",
      "Local News1",
      "News1,203",
      "Sports48",
    ]);
    // The headings are seen, and are not options a screen reader counts.
    expect(screen.getByText("Collections")).toHaveAttribute("role", "presentation");
    expect(screen.getByText("Groups")).toHaveAttribute("role", "presentation");
    expect(options()[0]).toHaveAttribute("aria-setsize", "8");
    expect(options()[3]).toHaveAttribute("aria-posinset", "4");
    // The collection in use is marked; no group is, and not All channels.
    expect(options().filter((option) => option.getAttribute("aria-selected") === "true")).toEqual([
      options()[2],
    ]);
  });

  it("picks a collection by its id and a group by its name, and passes over the headings with the arrows", () => {
    const { onChoose, onChooseCollection } = both(null, null);
    fireEvent.keyDown(find(), { key: "ArrowDown" });
    fireEvent.keyDown(find(), { key: "ArrowDown" });
    expect(pointed()).toHaveTextContent("Kids Picks");
    // Down from the last collection is the first group, not its heading.
    fireEvent.keyDown(find(), { key: "ArrowDown" });
    expect(pointed()).toHaveTextContent("Documentaries");
    fireEvent.keyDown(find(), { key: "ArrowUp" });
    fireEvent.keyDown(find(), { key: "Enter" });
    expect(onChooseCollection).toHaveBeenLastCalledWith("col-2");
    fireEvent.click(screen.getByRole("option", { name: /^Sports/ }));
    expect(onChoose).toHaveBeenLastCalledWith("Sports");
    fireEvent.click(screen.getByRole("option", { name: "All channels" }));
    expect(onChoose).toHaveBeenLastCalledWith(null);
  });

  it("speaks of collections alone when no group is offered", () => {
    render(
      <GroupPicker
        groups={[]}
        value={null}
        onChoose={() => {}}
        collections={{ items: collections, value: null, onChoose: () => {} }}
      />,
    );
    const search = screen.getByRole("combobox", { name: "Find a collection" });
    expect(screen.getByRole("listbox", { name: "Collections" })).toBeVisible();
    fireEvent.change(search, { target: { value: "zzz" } });
    expect(screen.getByRole("status")).toHaveTextContent("No collection has that name");
  });

  it("narrows both by what is typed, with no headings over one kind alone", () => {
    const { onChooseCollection } = both(null, null);
    fireEvent.change(find(), { target: { value: "kids" } });
    expect(options().map(seen)).toEqual(["All channels", "Kids Picks2", "Kids3"]);
    fireEvent.change(find(), { target: { value: "fam" } });
    expect(options().map(seen)).toEqual(["All channels", "Family4"]);
    expect(screen.queryByText("Collections")).toBeNull();
    fireEvent.keyDown(find(), { key: "Enter" });
    expect(onChooseCollection).toHaveBeenLastCalledWith("col-1");
    fireEvent.change(find(), { target: { value: "nothing" } });
    expect(screen.getByRole("status")).toHaveTextContent("No collection or group has that name");
  });
});
