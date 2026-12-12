import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { EmblaCarouselType, EmblaOptionsType } from "embla-carousel";
import useEmblaCarousel from "embla-carousel-react";
import { WheelGesturesPlugin } from "embla-carousel-wheel-gestures";
import { Direction } from "radix-ui";
import {
  createCarouselResizeController,
  getCarouselEmblaOptions,
  getCarouselWheelGestureOptions,
  wheelGesturesForDirection,
} from "@/lib/carouselEmbla";
import { prefersReducedMotion } from "@/hooks/usePrefersReducedMotion";

/**
 * After the slide list changes, Embla re-lays the row around its old snap, so
 * a card mounted with focus (a folded run handing focus to its replacement)
 * can sit outside the viewport. Bring that card's snap into view. Focus on a
 * slide that was already there, focus elsewhere, or a card in full view leaves
 * the row where it is.
 */
function keepNewFocusedSlideInView(
  api: EmblaCarouselType,
  previousSlides: ReadonlySet<HTMLElement>,
) {
  const focused = document.activeElement;
  if (!focused) return;
  const slides = api.slideNodes();
  const slide = slides.findIndex((node) => node.contains(focused));
  const node = slides[slide];
  if (!node || previousSlides.has(node)) return;
  const view = api.rootNode().getBoundingClientRect();
  const box = node.getBoundingClientRect();
  if (box.left >= view.left && box.right <= view.right) return;
  const snap = api.internalEngine().slideRegistry.findIndex((group) => group.includes(slide));
  if (snap >= 0) api.scrollTo(snap, prefersReducedMotion());
}

interface UseCarouselEmblaOptions {
  options?: EmblaOptionsType;
}

export function useCarouselEmbla({ options }: UseCarouselEmblaOptions = {}) {
  // Embla reinitialises when the options change, so a language switch re-lays the slides.
  const direction = Direction.useDirection();
  const [canScrollPrev, setCanScrollPrev] = useState(false);
  const [canScrollNext, setCanScrollNext] = useState(false);
  const canScrollPrevRef = useRef(false);
  const canScrollNextRef = useRef(false);
  const resizeControllerRef = useRef<ReturnType<typeof createCarouselResizeController> | null>(
    null,
  );
  if (resizeControllerRef.current === null) {
    resizeControllerRef.current = createCarouselResizeController();
  }
  const resizeController = resizeControllerRef.current;
  const emblaOptions = useMemo(
    () =>
      getCarouselEmblaOptions({
        direction,
        ...options,
        // Preserve deliberate opt-outs and custom observers. `true` means the
        // shared default, which is the coalesced path for every Silo carousel.
        watchResize:
          options?.watchResize === false || typeof options?.watchResize === "function"
            ? options.watchResize
            : resizeController.watchResize,
      }),
    [direction, options, resizeController],
  );
  const emblaPlugins = useMemo(
    () => [wheelGesturesForDirection(WheelGesturesPlugin(getCarouselWheelGestureOptions()))],
    [],
  );
  const [emblaRef, emblaApi] = useEmblaCarousel(emblaOptions, emblaPlugins);

  const updateScrollState = useCallback((api: EmblaCarouselType) => {
    const nextCanScrollPrev = api.canScrollPrev();
    const nextCanScrollNext = api.canScrollNext();

    if (nextCanScrollPrev !== canScrollPrevRef.current) {
      canScrollPrevRef.current = nextCanScrollPrev;
      setCanScrollPrev(nextCanScrollPrev);
    }
    if (nextCanScrollNext !== canScrollNextRef.current) {
      canScrollNextRef.current = nextCanScrollNext;
      setCanScrollNext(nextCanScrollNext);
    }
  }, []);

  useEffect(() => () => resizeController.cancel(), [resizeController]);

  useEffect(() => {
    if (!emblaApi) return;

    updateScrollState(emblaApi);
    emblaApi.on("select", updateScrollState);
    emblaApi.on("reInit", updateScrollState);
    let knownSlides = new Set(emblaApi.slideNodes());
    const onSlidesChanged = (api: EmblaCarouselType) => {
      keepNewFocusedSlideInView(api, knownSlides);
      knownSlides = new Set(api.slideNodes());
    };
    emblaApi.on("slidesChanged", onSlidesChanged);

    return () => {
      emblaApi.off("select", updateScrollState);
      emblaApi.off("reInit", updateScrollState);
      emblaApi.off("slidesChanged", onSlidesChanged);
    };
  }, [emblaApi, updateScrollState]);

  // Under reduced motion a page turn jumps instead of sliding a row of slides.
  const scrollPrev = useCallback(() => {
    emblaApi?.scrollPrev(prefersReducedMotion());
  }, [emblaApi]);

  const scrollNext = useCallback(() => {
    emblaApi?.scrollNext(prefersReducedMotion());
  }, [emblaApi]);

  return {
    emblaApi,
    emblaRef,
    canScrollPrev,
    canScrollNext,
    scrollPrev,
    scrollNext,
  };
}
