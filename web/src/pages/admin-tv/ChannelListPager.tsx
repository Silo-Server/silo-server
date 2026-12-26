import { useEffect, useRef, useState, type FocusEvent } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";

import { Button } from "@/components/ui/button";
import { numberText, useT } from "@/i18n";

type PagerButton = "previous" | "next";

/**
 * Previous and Next for a list read a page at a time, with where the page
 * is among the pages there are. A button that is pressed goes off while its
 * page is on its way, and for good at the first or the last page; a browser
 * drops the keyboard from a button that goes off. Once the page has
 * settled the keyboard is put back: on the same button if it is on again,
 * on the other one if it is not. Focus is moved for nothing else.
 */
export function ChannelListPager({
  page,
  pages,
  settled,
  label,
  onPrevious,
  onNext,
}: {
  /**
   * What the pages are of, where a page has more than one pager: two
   * landmarks of one name cannot be told apart. Left out, "Pagination".
   */
  label?: string;
  page: number;
  /** A cursor page may have no total. */
  pages?: number;
  /** The page shown is the one asked for. */
  settled: boolean;
  onPrevious: () => void;
  /** Absent when there is no next page, or it cannot be asked for yet. */
  onNext?: () => void;
}) {
  const t = useT();
  const previous = useRef<HTMLButtonElement>(null);
  const next = useRef<HTMLButtonElement>(null);
  // Which button has the keyboard, as its focus and blur events say. A
  // button that goes off under the keyboard is still the one that had it:
  // only a blur from a button that is on is the keyboard leaving.
  const held = useRef<PagerButton | null>(null);
  const focused = (button: PagerButton) => () => {
    held.current = button;
  };
  const blurred = (button: PagerButton) => (event: FocusEvent<HTMLButtonElement>) => {
    if (held.current === button && !event.currentTarget.disabled) held.current = null;
  };
  const previousOff = page <= 1;
  const nextOff = !onNext;
  useEffect(() => {
    const had = held.current;
    if (!settled || had === null) return;
    const [mine, other] =
      had === "previous" ? [previous.current, next.current] : [next.current, previous.current];
    const active = document.activeElement;
    // Still on the button, and it is on: nothing was dropped.
    if (active === mine && mine && !mine.disabled) return;
    // Dropped to the page, or left on the dead button. Anything else took
    // the keyboard meanwhile and keeps it.
    const dropped = active === null || active === document.body || active === mine;
    if (!dropped) {
      held.current = null;
      return;
    }
    const to = mine && !mine.disabled ? mine : other;
    if (to && !to.disabled) to.focus();
    else held.current = null;
  }, [settled, previousOff, nextOff]);
  // The page is said once it is the page shown, never while the rows of
  // the last one are still up.
  const [said, setSaid] = useState(page);
  if (settled && said !== page) setSaid(page);
  return (
    <nav
      aria-label={label ?? t("web.ui.pagination.label")}
      className="flex items-center justify-end gap-2 text-sm"
    >
      <span aria-live="polite" className="text-muted-foreground">
        {pages === undefined
          ? t("web.ui.pagination.page", { page: numberText(said) })
          : t("web.ui.pagination.compact", { page: numberText(said), pages: numberText(pages) })}
      </span>
      <Button
        ref={previous}
        type="button"
        variant="outline"
        size="icon-sm"
        disabled={previousOff}
        aria-label={t("web.ui.pagination.previous")}
        onClick={onPrevious}
        onFocus={focused("previous")}
        onBlur={blurred("previous")}
      >
        <ChevronLeft aria-hidden="true" />
      </Button>
      <Button
        ref={next}
        type="button"
        variant="outline"
        size="icon-sm"
        disabled={nextOff}
        aria-label={t("web.ui.pagination.next")}
        onClick={onNext}
        onFocus={focused("next")}
        onBlur={blurred("next")}
      >
        <ChevronRight aria-hidden="true" />
      </Button>
    </nav>
  );
}
