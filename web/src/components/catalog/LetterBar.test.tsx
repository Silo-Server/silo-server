import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { CatalogLetter } from "@/hooks/queries/catalog";

import LetterBar from "./LetterBar";

afterEach(cleanup);

const LETTERS: CatalogLetter[] = [
  { letter: "#", count: 1, position: 0 },
  { letter: "A", count: 2, position: 1 },
  { letter: "B", count: 3, position: 3 },
];

describe("LetterBar", () => {
  it("renders without a panel backing while keeping the active highlight and scrub bubble", () => {
    const onJump = vi.fn();
    render(<LetterBar letters={LETTERS} activeLetter="A" columns={1} onJump={onJump} />);

    const toolbar = screen.getByRole("toolbar");
    expect(toolbar.className).not.toContain("surface-panel");
    expect(toolbar.className).not.toContain("border");
    expect(toolbar.className).not.toContain("rounded-full");
    expect(toolbar.className).not.toContain("rounded-2xl");

    const activeButton = screen.getByRole("button", { name: /^A,/ });
    expect(activeButton.getAttribute("aria-current")).toBe("true");
    expect(activeButton.className).toContain("bg-primary");
    expect(activeButton.className).toContain("text-primary-foreground");

    const letterB = screen.getByRole("button", { name: /^B,/ });
    const originalElementFromPoint = document.elementFromPoint;
    document.elementFromPoint = () => letterB;
    toolbar.setPointerCapture = vi.fn();
    try {
      fireEvent.pointerDown(toolbar, {
        pointerId: 1,
        pointerType: "touch",
        clientX: 10,
        clientY: 20,
      });
      expect(onJump).toHaveBeenCalledWith(LETTERS[2]);
      const bubble = toolbar.querySelector('span[aria-hidden="true"]');
      expect(bubble?.textContent).toBe("B");
    } finally {
      document.elementFromPoint = originalElementFromPoint;
    }
  });
});
