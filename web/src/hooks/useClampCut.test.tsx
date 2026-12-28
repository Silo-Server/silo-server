import { act, render } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

describe("useClampCut", () => {
  afterEach(() => {
    document.documentElement.removeAttribute("dir");
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    vi.resetModules();
  });

  it("skips computed style and layout reads for same-direction ASCII text on an LTR page", async () => {
    vi.stubGlobal("CSS", { supports: () => true });
    const { useClampCut } = await import("./useClampCut");
    const getComputedStyleSpy = vi.spyOn(window, "getComputedStyle");

    function Sample({ text }: { text: string }) {
      const ref = useClampCut<HTMLHeadingElement>(text);
      return (
        <h3 ref={ref} dir="auto" className="bidi-text">
          {text}
        </h3>
      );
    }

    const { container } = render(<Sample text="Evening News Live" />);
    await act(async () => {
      await Promise.resolve();
    });

    expect(getComputedStyleSpy).not.toHaveBeenCalled();
    expect(container.querySelector("h3")).not.toHaveAttribute("data-clamp-cut");
  });

  it("measures opposite-direction RTL text on an LTR page and promotes elements when html dir flips", async () => {
    vi.stubGlobal("CSS", { supports: () => true });
    const { useClampCut } = await import("./useClampCut");

    function Sample({ text }: { text: string }) {
      const ref = useClampCut<HTMLHeadingElement>(text);
      return (
        <h3 ref={ref} dir="auto" className="bidi-text">
          {text}
        </h3>
      );
    }

    const getComputedStyleSpy = vi
      .spyOn(window, "getComputedStyle")
      .mockImplementation((el: Element) => {
        const isHeading = el.tagName === "H3";
        const text = el.textContent ?? "";
        const isRtlText = /[\u0590-\u08FF]/.test(text);
        const docRtl = document.documentElement.dir === "rtl";
        return {
          direction: isHeading ? (isRtlText ? "rtl" : "ltr") : docRtl ? "rtl" : "ltr",
          fontSize: "20px",
        } as CSSStyleDeclaration;
      });

    // Overflow of half the font size can come from tall glyphs.
    const { container, rerender } = render(<Sample text="أخبار المساء" />);
    const h3 = container.querySelector("h3")!;
    Object.defineProperty(h3, "scrollHeight", { configurable: true, value: 50 });
    Object.defineProperty(h3, "clientHeight", { configurable: true, value: 40 });
    await act(async () => {
      await Promise.resolve();
    });
    expect(getComputedStyleSpy).toHaveBeenCalled();
    expect(h3).not.toHaveAttribute("data-clamp-cut");

    // Overflow beyond half the font size marks the opposite-direction text as cut.
    Object.defineProperty(h3, "scrollHeight", { configurable: true, value: 51 });
    rerender(<Sample text="أخبار المساء اليوم" />);
    await act(async () => {
      await Promise.resolve();
    });
    expect(h3).toHaveAttribute("data-clamp-cut");

    // Switching to ASCII text removes data-clamp-cut and skips layout reads.
    getComputedStyleSpy.mockClear();
    rerender(<Sample text="Evening News" />);
    await act(async () => {
      await Promise.resolve();
    });
    expect(getComputedStyleSpy).not.toHaveBeenCalled();
    expect(h3).not.toHaveAttribute("data-clamp-cut");

    // Switching document direction to RTL promotes mounted LTR titles via MutationObserver.
    await act(async () => {
      document.documentElement.dir = "rtl";
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(getComputedStyleSpy).toHaveBeenCalled();
    expect(h3).toHaveAttribute("data-clamp-cut");
  });
});
