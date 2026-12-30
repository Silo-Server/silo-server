import { useRef, useState } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { SubtitlePosition } from "@/hooks/useSubtitlePlaceDraft";
import type { SubtitlePlace } from "@/lib/subtitlePosition";
import { useSubtitleMove } from "../hooks/useSubtitleMove";
import { SubtitleOverlay } from "./SubtitleOverlay";

const save = vi.fn(async (_change: Partial<SubtitlePosition>) => undefined);

interface HarnessProps {
  cues?: string[];
  place?: SubtitlePlace;
  fixedTrack?: boolean;
  subtitlesOn?: boolean;
  startMoving?: boolean;
  interrupted?: boolean;
}

/** The player's part of moving: the button that starts it, and its key handler. */
function Harness({
  cues = [],
  place = {},
  fixedTrack = false,
  subtitlesOn = true,
  startMoving = true,
  interrupted = false,
}: HarnessProps) {
  const [moving, setMoving] = useState(startMoving);
  const [savedPlace] = useState(place);
  const videoRef = useRef<HTMLVideoElement>(null);
  const move = useSubtitleMove({
    position: "bottom",
    place: savedPlace,
    canMove: true,
    save,
    videoRef,
    subtitlesOn,
    fixedTrack,
    captionsElsewhere: false,
    foreground: true,
    interrupted,
    moving,
    setMoving,
    onDone: () => undefined,
  });
  return (
    <div>
      <video ref={videoRef} />
      <button onClick={(event) => move.row?.begin(event.currentTarget)}>open</button>
      <span data-testid="blocked">{String(move.row?.blocked)}</span>
      <SubtitleOverlay
        cues={cues}
        move={move}
        positionStyle={{ bottom: "50px" }}
        cueStyle={{}}
        filter={undefined}
        hudInsetPx={0}
        target={null}
      />
    </div>
  );
}

describe("SubtitleOverlay", () => {
  afterEach(async () => {
    // Closing the player sends a place still waiting, which the next test must not see.
    cleanup();
    await Promise.resolve();
    vi.clearAllMocks();
    vi.restoreAllMocks();
  });

  it("moves every line on screen as one block, in order", () => {
    render(<Harness startMoving={false} place={{ positionY: 80 }} cues={["first", "second"]} />);
    const stack = screen.getByTestId("subtitle-stack");
    expect([...stack.children].map((line) => line.textContent)).toEqual(["first", "second"]);
  });

  it("gives every key to the move mode, then hands focus back", () => {
    const playerKeys = vi.fn();
    document.addEventListener("keydown", playerKeys);
    render(<Harness startMoving={false} place={{ positionY: 40 }} cues={["hello"]} />);
    const opener = screen.getByText("open");
    fireEvent.click(opener);

    const bar = screen.getByRole("dialog");
    expect(bar).toHaveFocus();
    for (const key of ["ArrowUp", "ArrowUp", "ArrowLeft", " ", "k", "m"]) {
      fireEvent.keyDown(document.activeElement!, { key });
    }
    expect(screen.getByRole("status")).toHaveTextContent("Height 42, left 1");
    expect(save).not.toHaveBeenCalled();

    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(playerKeys).not.toHaveBeenCalled();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(opener).toHaveFocus();
    expect(save.mock.calls[0]![0]).toEqual({ place: { positionX: -1, positionY: 42 } });

    fireEvent.keyDown(opener, { key: "ArrowLeft" });
    expect(playerKeys).toHaveBeenCalledTimes(1);
    document.removeEventListener("keydown", playerKeys);
  });

  it("keeps focus on a button that has nothing left to do", () => {
    render(<Harness place={{ positionY: 99 }} cues={["hello"]} />);
    for (const [name, place] of [
      ["Move up", "Height 100"],
      ["Reset position", "Bottom"],
    ] as const) {
      const button = screen.getByRole("button", { name });
      button.focus();
      fireEvent.click(button);
      fireEvent.click(button);
      expect(screen.getByRole("status")).toHaveTextContent(place);
      expect(button).toHaveFocus();
      expect(button).toBeEnabled();
    }
  });

  it("stores nothing when nothing was moved, and shows a sample without a cue", () => {
    render(<Harness />);
    expect(screen.getByTestId("subtitle-stack")).toHaveTextContent("Subtitles will appear here");
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(save).not.toHaveBeenCalled();
    // Still laid out, so the menu knows where text would be, but not shown.
    expect(screen.getByTestId("subtitle-stack")).toHaveAttribute("aria-hidden", "true");
  });

  it("keeps the second click of a double-clicked Done off the player", () => {
    vi.useFakeTimers();
    render(<Harness cues={["hello"]} />);
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(screen.getByTestId("subtitle-move-shield")).toBeInTheDocument();
    act(() => vi.advanceTimersByTime(1000));
    expect(screen.queryByTestId("subtitle-move-shield")).toBeNull();
    vi.useRealTimers();
  });

  it("ends when the viewer's track turns into one that can't move", () => {
    const { rerender } = render(<Harness cues={["hello"]} />);
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    act(() => rerender(<Harness fixedTrack />));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByTestId("blocked")).toHaveTextContent("track");
  });

  it("gets out of the way of a card over the picture, such as a lost connection", () => {
    const { rerender } = render(<Harness startMoving={false} cues={["hello"]} />);
    fireEvent.click(screen.getByText("open"));
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    act(() => rerender(<Harness startMoving={false} cues={["hello"]} interrupted />));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByTestId("subtitle-move-shield")).toBeNull();
    // The card may have taken focus already.
    expect(screen.getByText("open")).not.toHaveFocus();
  });

  it("offers no moving while subtitles are off", () => {
    render(<Harness startMoving={false} subtitlesOn={false} />);
    expect(screen.getByTestId("blocked")).toHaveTextContent("undefined");
  });

  describe("dragging in a 1000 by 700 player", () => {
    const pointer = (type: "Down" | "Move" | "Up", x: number, y: number, pointerId = 1) =>
      fireEvent[`pointer${type}`](screen.getByTestId("subtitle-stack"), {
        button: 0,
        clientX: x,
        clientY: y,
        pointerId,
      });
    const value = () => screen.getByRole("status").textContent;

    beforeEach(() => {
      const captured = new Set<number>();
      // The text is 200 by 100 with its top at 450; jsdom lays nothing out.
      Object.assign(HTMLElement.prototype, {
        setPointerCapture: (id: number) => captured.add(id),
        hasPointerCapture: (id: number) => captured.has(id),
      });
      vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
      vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(700);
      vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(100);
      vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockReturnValue(450);
      vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
        this: HTMLElement,
      ) {
        return this.dataset.testid === "subtitle-stack"
          ? new DOMRect(400, 450, 200, 100)
          : new DOMRect(0, 0, 1000, 700);
      });
    });
    afterEach(() => {
      Object.assign(HTMLElement.prototype, {
        setPointerCapture: undefined,
        hasPointerCapture: undefined,
      });
    });

    it("leaves the height unset until the pointer goes up or down", () => {
      render(<Harness cues={["hello"]} />);
      pointer("Down", 500, 500);
      pointer("Move", 600, 500);
      expect(value()).toBe("Right 10");
      // Back near the centre line, where it snaps, with a hand's wobble.
      pointer("Move", 515, 502);
      expect(value()).toBe("Bottom");
      pointer("Move", 600, 502);
      pointer("Up", 600, 502);
      fireEvent.click(screen.getByRole("button", { name: "Done" }));
      expect(save.mock.lastCall![0]).toEqual({ place: { positionX: 10 } });
    });

    it("follows the finger that took the text, whatever a second one does", () => {
      render(<Harness place={{ positionY: 10 }} cues={["hello"]} />);
      pointer("Down", 500, 500);
      pointer("Move", 500, 300);
      expect(value()).toBe("Height 58");
      pointer("Down", 540, 320, 2);
      pointer("Move", 700, 100, 2);
      pointer("Up", 700, 100, 2);
      expect(value()).toBe("Height 58");
      pointer("Move", 500, 200);
      expect(value()).toBe("Height 75");
    });

    it("goes from the top edge to the bottom edge, and shows where it ends", () => {
      const { container } = render(<Harness place={{ positionY: 10 }} cues={["hello"]} />);
      expect(container.querySelector(".border-white\\/30")).toHaveClass("inset-y-0");
      pointer("Down", 500, 500);
      pointer("Move", 500, 56);
      expect(value()).toBe("Height 99");
      pointer("Move", 500, 20);
      expect(value()).toBe("Height 100");
      pointer("Move", 500, 644);
      expect(value()).toBe("Height 1");
      pointer("Move", 500, 690);
      expect(value()).toBe("Height 0");
    });

    it("lets go of the text when the mode ends during a drag", () => {
      render(<Harness place={{ positionY: 10 }} cues={["hello"]} />);
      pointer("Down", 500, 500);
      pointer("Move", 500, 300);
      expect(value()).toBe("Height 58");
      fireEvent.keyDown(document.activeElement!, { key: "Escape" });
      fireEvent.click(screen.getByText("open"));
      // The button came up while the mode was off, so this is only a hover.
      pointer("Move", 500, 200);
      expect(value()).toBe("Height 58");
    });
  });

  it("steps up from a preset whose long lines wrap once they are moved", () => {
    const wrapped = (stack: HTMLElement) => stack.style.maxWidth.endsWith("px");
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
    vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(700);
    const height = vi.spyOn(HTMLElement.prototype, "offsetHeight", "get");
    height.mockImplementation(function (this: HTMLElement) {
      return wrapped(this) ? 240 : 120;
    });
    const top = vi.spyOn(HTMLElement.prototype, "offsetTop", "get");
    top.mockImplementation(function (this: HTMLElement) {
      return 700 - 50 - (wrapped(this) ? 240 : 120);
    });
    render(<Harness cues={["a long line", "and its translation"]} />);
    fireEvent.click(screen.getByRole("button", { name: "Move up" }));
    // Its bottom edge was 50 px up, and one step of what 240 px leaves free is 4.6 px.
    expect(screen.getByRole("status")).toHaveTextContent("Height 12");
  });

  it("limits how fast a held arrow moves the text, and leaves media keys alone", () => {
    const playerKeys = vi.fn();
    document.addEventListener("keydown", playerKeys);
    render(<Harness place={{ positionY: 40 }} cues={["hello"]} />);
    const press = (key: string, repeat: boolean) =>
      fireEvent.keyDown(document.activeElement!, { key, repeat });
    press("ArrowUp", false);
    for (let i = 0; i < 5; i++) press("ArrowUp", true);
    expect(screen.getByRole("status")).toHaveTextContent("Height 41");
    press("MediaPlayPause", false);
    expect(playerKeys).toHaveBeenCalledTimes(1);
    document.removeEventListener("keydown", playerKeys);
  });
});
