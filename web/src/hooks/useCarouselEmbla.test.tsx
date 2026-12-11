import { renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { EmblaCarouselType } from "embla-carousel";
import { useCarouselEmbla } from "./useCarouselEmbla";

const fakeApi = vi.hoisted(() => ({ current: null as unknown }));
vi.mock("embla-carousel-react", () => ({
  default: () => [() => {}, fakeApi.current],
}));

function rect(left: number, width: number): DOMRect {
  return { left, right: left + width, top: 0, bottom: 100, width, height: 100 } as DOMRect;
}

/**
 * A row of four 100px slides, two per snap, in a 200px viewport scrolled to
 * the first snap: slides 2 and 3 sit past the viewport's end. replaceSlide
 * swaps a slide for a newly mounted one, as folding a run does.
 */
function makeCarousel() {
  const root = document.createElement("div");
  root.getBoundingClientRect = () => rect(0, 200);
  const makeSlide = (i: number) => {
    const slide = document.createElement("li");
    slide.append(document.createElement("button"));
    slide.getBoundingClientRect = () => rect(i * 100, 100);
    return slide;
  };
  const slides = [0, 1, 2, 3].map(makeSlide);
  root.append(...slides);
  const replaceSlide = (i: number) => {
    const slide = makeSlide(i);
    slides[i]!.replaceWith(slide);
    slides[i] = slide;
    return slide.querySelector("button")!;
  };
  document.body.append(root);
  const handlers = new Map<string, Set<(api: EmblaCarouselType) => void>>();
  const api = {
    canScrollPrev: () => false,
    canScrollNext: () => true,
    rootNode: () => root,
    slideNodes: () => slides,
    internalEngine: () => ({
      slideRegistry: [
        [0, 1],
        [2, 3],
      ],
    }),
    scrollTo: vi.fn(),
    on: (event: string, cb: (api: EmblaCarouselType) => void) => {
      if (!handlers.has(event)) handlers.set(event, new Set());
      handlers.get(event)!.add(cb);
      return api;
    },
    off: (event: string, cb: (api: EmblaCarouselType) => void) => {
      handlers.get(event)?.delete(cb);
      return api;
    },
  };
  const emit = (event: string) =>
    handlers.get(event)?.forEach((cb) => cb(api as unknown as EmblaCarouselType));
  fakeApi.current = api;
  return { api, slides, emit, replaceSlide };
}

describe("useCarouselEmbla", () => {
  afterEach(() => {
    document.body.innerHTML = "";
  });

  it("scrolls to the snap of a newly mounted focused slide left out of view", () => {
    const { api, emit, replaceSlide } = makeCarousel();
    renderHook(() => useCarouselEmbla());

    replaceSlide(3).focus();
    emit("slidesChanged");

    expect(api.scrollTo).toHaveBeenCalledWith(1, expect.any(Boolean));
  });

  it("leaves the row alone unless a new slide outside the view took focus", () => {
    const { api, slides, emit, replaceSlide } = makeCarousel();
    renderHook(() => useCarouselEmbla());

    // A new focused slide already in view.
    replaceSlide(1).focus();
    emit("slidesChanged");

    // A slide that was there before, out of view, keeps focus as others change.
    slides[3]!.querySelector("button")!.focus();
    emit("slidesChanged");

    const outside = document.createElement("button");
    document.body.append(outside);
    outside.focus();
    emit("slidesChanged");

    replaceSlide(2).focus();
    emit("reInit");
    emit("select");

    expect(api.scrollTo).not.toHaveBeenCalled();
  });
});
