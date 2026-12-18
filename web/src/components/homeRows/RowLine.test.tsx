import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { HomeRow } from "@/lib/homeRows/types";
import { RowLine } from "./RowLine";

function makeRow(overrides: Partial<HomeRow> = {}): HomeRow {
  return {
    id: "row-1",
    title: "Recently Added in Classic Cinema 4K",
    titleKey: {
      title: "Recently Added in Classic Cinema 4K",
      key: "home.section.recentlyAddedIn",
      args: { library: "Classic Cinema 4K" },
    },
    sectionType: "recently_added",
    itemLimit: 20,
    hero: false,
    shown: true,
    own: false,
    config: {},
    ...overrides,
  };
}

function renderRowLine(row: HomeRow) {
  return render(
    <ul>
      <RowLine
        row={row}
        surface="admin"
        page={{ kind: "home" }}
        pageLabel="Home"
        description={["Movies"]}
        peek={null}
        handleProps={{}}
        menu={<span />}
        onShownChange={vi.fn()}
      />
    </ul>,
  );
}

describe("RowLine parameterized title bidi isolation", () => {
  it.each([
    {
      key: "home.section.recentlyAddedIn",
      argName: "library",
      embedded: "Classic Science Fiction Archive",
      title: "Recently Added in Classic Science Fiction Archive",
    },
    {
      key: "home.section.recentlyReleasedIn",
      argName: "library",
      embedded: "Classic Science Fiction Archive",
      title: "Recently Released in Classic Science Fiction Archive",
    },
    {
      key: "home.section.recentlyReleasedEpisodesIn",
      argName: "library",
      embedded: "Documentary Series Archive",
      title: "Recently Released Episodes in Documentary Series Archive",
    },
    {
      key: "home.section.becauseYouWatchedTitle",
      argName: "title",
      embedded: "مغامرات المرصد الليلي",
      title: "Because You Watched مغامرات المرصد الليلي",
    },
  ])(
    "isolates the embedded name in dir=auto for $key while keeping a plain move-handle label",
    ({ key, argName, embedded, title }) => {
      const { container } = renderRowLine(
        makeRow({
          title,
          titleKey: { title, key, args: { [argName]: embedded } },
        }),
      );

      const isolated = container.querySelector('[dir="auto"]');
      expect(isolated).not.toBeNull();
      expect(isolated?.textContent).toBe(embedded);
      expect(isolated?.className).toContain("bidi-text");
      expect(isolated?.className).toContain("truncate");

      const handle = screen.getByRole("button", { name: `Move ${title}` });
      expect(handle).toBeTruthy();
    },
  );

  it("isolates the embedded name when the row is collapsed", () => {
    const { container } = renderRowLine(makeRow({ shown: false }));

    const isolated = container.querySelector('b [dir="auto"]');
    expect(isolated).not.toBeNull();
    expect(isolated?.textContent).toBe("Classic Cinema 4K");
    expect(isolated?.className).toContain("basis-[6em]");

    const handle = screen.getByRole("button", {
      name: "Move Recently Added in Classic Cinema 4K",
    });
    expect(handle).toBeTruthy();
  });

  it("matches the suffix rather than an earlier substring in server English fallback", () => {
    const serverTitle = "Recently Added in Added";
    const { container } = renderRowLine(
      makeRow({
        title: serverTitle,
        titleKey: {
          title: serverTitle,
          key: "home.section.recentlyAddedIn",
          args: { library: "Added" },
        },
      }),
    );

    const isolated = container.querySelector('[dir="auto"]');
    expect(isolated?.textContent).toBe("Added");
    expect(isolated?.previousSibling?.textContent).toBe("Recently Added in ");
    expect(isolated?.nextSibling).toBeNull();
  });

  it("preserves server English wording when it differs from the English catalog", () => {
    const serverTitle = "Recently added to Classic Cinema 4K";
    const { container } = renderRowLine(
      makeRow({
        title: serverTitle,
        titleKey: {
          title: serverTitle,
          key: "home.section.recentlyAddedIn",
          args: { library: "Classic Cinema 4K" },
        },
      }),
    );

    const isolated = container.querySelector('[dir="auto"]');
    expect(isolated?.textContent).toBe("Classic Cinema 4K");
    expect(container.textContent).toContain(serverTitle);
    expect(screen.getByRole("button", { name: `Move ${serverTitle}` })).toBeTruthy();
  });

  it("falls back to whole-title dir=auto when the row was renamed by the user", () => {
    const { container } = renderRowLine(
      makeRow({
        title: "My Custom Row Name",
      }),
    );

    const dirAuto = container.querySelector('[dir="auto"]');
    expect(dirAuto).not.toBeNull();
    expect(dirAuto?.textContent).toBe("My Custom Row Name");
    expect(dirAuto?.className).not.toContain("bidi-text");
  });

  it("renders non-parameterized server titles without dir=auto", () => {
    const { container } = renderRowLine(
      makeRow({
        title: "Continue Watching",
        titleKey: { title: "Continue Watching", key: "home.section.continueWatching" },
      }),
    );

    expect(container.querySelector('[dir="auto"]')).toBeNull();
    expect(container.textContent).toContain("Continue Watching");
  });
});
