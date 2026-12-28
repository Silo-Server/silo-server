import { closestCenter, type ClientRect } from "@dnd-kit/core";
import { describe, expect, it } from "vitest";
import { rowByRowKeyboardCoordinates } from "./useSortableList";

type Args = Parameters<typeof rowByRowKeyboardCoordinates>[1];

const HEIGHTS = { a: 67, b: 67, tall: 157, c: 67, d: 67 };
const items = Object.keys(HEIGHTS);

function rectAt(top: number, height: number): ClientRect {
  return { top, height, left: 0, width: 300, right: 300, bottom: top + height };
}

/** The rows the tall one is over after each press, as the list's own collision detection sees it. */
function press(code: "ArrowUp" | "ArrowDown", times: number) {
  let y = 0;
  const droppableRects = new Map(
    Object.entries(HEIGHTS).map(([id, height]) => {
      const rect = rectAt(y, height);
      y += height;
      return [id, rect] as const;
    }),
  );
  const containers = items.map((id, index) => ({
    id,
    key: id,
    disabled: false,
    data: { current: { sortable: { containerId: "rows", index, items } } },
    node: { current: document.createElement("li") },
    rect: { current: droppableRects.get(id) ?? null },
  }));
  const active = { ...containers[2]!, rect: { current: { initial: null, translated: null } } };
  const droppableContainers = Object.assign(new Map(containers.map((c) => [c.id, c])), {
    getEnabled: () => containers,
  });
  let collisionRect = droppableRects.get("tall")!;
  let over = containers[2]!;
  return Array.from({ length: times }, () => {
    const currentCoordinates = { x: collisionRect.left, y: collisionRect.top };
    const context = { active, over, collisionRect, droppableRects, droppableContainers };
    const next = rowByRowKeyboardCoordinates(new KeyboardEvent("keydown", { code }), {
      active: active.id,
      currentCoordinates,
      context: { ...context, scrollableAncestors: [] } as unknown as Args["context"],
    });
    if (next) collisionRect = rectAt(next.y, collisionRect.height);
    const [hit] = closestCenter({
      active,
      collisionRect,
      droppableRects,
      droppableContainers: containers,
      pointerCoordinates: null,
    });
    over = containers.find(({ id }) => id === hit!.id)!;
    return over.id;
  });
}

describe("rowByRowKeyboardCoordinates", () => {
  it("moves a row much taller than its neighbours one place per press, to either end", () => {
    expect(press("ArrowUp", 3)).toEqual(["b", "a", "a"]);
    expect(press("ArrowDown", 3)).toEqual(["c", "d", "d"]);
  });
});
