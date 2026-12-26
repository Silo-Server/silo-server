import { useEffect, useMemo, useState, type ReactNode, type Ref } from "react";
import { ChevronLeft, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "@/components/ui/dialog";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useTextScaleFactor } from "@/hooks/useTheme";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { StepDialogScrollContext } from "./stepDialogScroll";

/**
 * Viewport height, in the app's rem, needed to keep the dialog header pinned
 * above a separately scrolling body. Below it (for example at a large browser
 * font size with Extra Large Text Size, or a landscape phone), the header
 * scrolls with the body so the list keeps a usable height. At the default
 * 16 px font size this is 448 px.
 */
const MIN_PINNED_HEADER_HEIGHT_REM = 28;

/** "Step 1 of 2 · note": the progress line for a footer. Phones show only the count. */
export function StepCount({ step, children }: { step: 1 | 2; children: string }) {
  const t = useT();
  return (
    <span className="text-muted-foreground inline-flex min-w-0 items-center gap-2 text-[0.8125rem]">
      <i aria-hidden className="bg-foreground h-1 w-[18px] shrink-0 rounded-full" />
      <i
        aria-hidden
        className={cn(
          "h-1 w-[18px] shrink-0 rounded-full",
          step === 2 ? "bg-foreground" : "bg-border",
        )}
      />
      <span className="shrink-0">{t("web.ui.stepDialog.stepCount", { step, total: 2 })}</span>
      {/* Phones only fit the step count; screen readers still hear the note. */}
      <span aria-hidden className="max-sm:hidden">
        {/* eslint-disable-next-line formatjs/no-literal-string-in-jsx -- a decorative separator, hidden from assistive tech */}
        {"·"}
      </span>
      <span className="truncate max-sm:sr-only">{children}</span>
    </span>
  );
}

/** Each open step dialog's content, to the element that opened it. */
const openers = new WeakMap<Element, HTMLElement | null>();

/**
 * The centered dialog of a two-step flow (pick, then fill in). At 64rem (1024px
 * at default text size) and up it is centered; below, a bottom sheet, and the
 * form step takes the whole screen. `size` sets its shape: "picker" is the tall
 * 62.5rem step, "form" the 55rem one, and "choice" a 62.5rem step only as tall
 * as its few cards.
 *
 * It opens with no Radix trigger, so it keeps the element that had focus when
 * it mounted and gives focus back to it on close. When a link in one step
 * dialog swaps it for another, that element is gone by then, so focus goes
 * back to what opened the first dialog.
 */
export function StepDialog({
  size,
  onClose,
  onOpenFocus,
  back,
  title,
  titleRef,
  description,
  header,
  children,
  notice,
  footerStart = <span />,
  actions,
}: {
  size: "picker" | "form" | "choice";
  onClose: () => void;
  /** Puts focus where the step starts when the dialog opens. */
  onOpenFocus: () => void;
  /** A link back to the other step, above the title. */
  back?: { label: string; onClick: () => void } | null;
  title: string;
  titleRef?: Ref<HTMLHeadingElement>;
  description: ReactNode;
  /** Under the description, for a search field. */
  header?: ReactNode;
  children: ReactNode;
  /** Between the body and the footer, for a conflict or status line. */
  notice?: ReactNode;
  footerStart?: ReactNode;
  /** The footer's buttons after Cancel. */
  actions?: ReactNode;
}) {
  const t = useT();
  const scrollHeader = useMediaQuery(
    `(height < ${MIN_PINNED_HEADER_HEIGHT_REM * useTextScaleFactor()}rem)`,
  );
  const [scrollEl, setScrollEl] = useState<HTMLDivElement | null>(null);
  const [scrollPaddingTop, setScrollPaddingTop] = useState<number | null>(null);
  const scrollContext = useMemo(
    () => ({
      scrollHeader,
      scroller: scrollHeader ? scrollEl : null,
      setScrollPaddingTop,
    }),
    [scrollHeader, scrollEl],
  );

  // Keep a sticky sidebar rail bounded to the dialog's visible scrollport while
  // the header scrolls with the body.
  useEffect(() => {
    if (!scrollHeader || !scrollEl) return;
    const syncHeight = () => {
      scrollEl.style.setProperty("--step-dialog-scroll-h", `${scrollEl.clientHeight}px`);
    };
    syncHeight();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(syncHeight);
    observer.observe(scrollEl);
    return () => {
      observer.disconnect();
      scrollEl.style.removeProperty("--step-dialog-scroll-h");
    };
  }, [scrollHeader, scrollEl]);

  const [returnFocus] = useState(() => {
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const from = opener?.closest("[data-step-dialog]");
    return { opener, fallback: (from && openers.get(from)) || null };
  });

  const closeButton = (
    <DialogClose className="text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:ring-ring/50 absolute end-[18px] top-[18px] grid size-[44px] place-items-center rounded-[10px] outline-none focus-visible:ring-[3px] lg:size-[34px]">
      <X aria-hidden className="size-[18px]" />
      <span className="sr-only">{t("web.ui.close")}</span>
    </DialogClose>
  );

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        ref={(node) => {
          if (node) openers.set(node, returnFocus.opener);
        }}
        data-step-dialog=""
        showCloseButton={false}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          const { opener, fallback } = returnFocus;
          (opener?.isConnected ? opener : fallback)?.focus();
        }}
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          onOpenFocus();
        }}
        className={cn(
          "flex flex-col gap-0 overflow-hidden rounded-[20px] p-0 sm:max-w-none",
          "max-lg:start-0 max-lg:top-auto max-lg:bottom-0 max-lg:w-full max-lg:max-w-none max-lg:translate-x-0 max-lg:translate-y-0 max-lg:rounded-b-none",
          size === "picker" &&
            "max-lg:h-[calc(100dvh-min(2.5rem,40px))] max-lg:max-h-none lg:h-[min(53.75rem,calc(100dvh-min(4rem,64px)))] lg:w-[min(62.5rem,calc(100vw-min(3rem,48px)))]",
          size === "form" &&
            "max-lg:h-dvh max-lg:max-h-none max-lg:rounded-none lg:max-h-[calc(100dvh-min(4rem,64px))] lg:w-[min(55rem,calc(100vw-min(3rem,48px)))]",
          size === "choice" &&
            "max-lg:max-h-[calc(100dvh-min(2.5rem,40px))] lg:max-h-[calc(100dvh-min(4rem,64px))] lg:w-[min(62.5rem,calc(100vw-min(3rem,48px)))]",
        )}
      >
        <StepDialogScrollContext value={scrollContext}>
          <div
            ref={setScrollEl}
            style={scrollHeader && scrollPaddingTop ? { scrollPaddingTop } : undefined}
            className={cn(
              "relative min-h-0 flex-auto",
              scrollHeader ? "overflow-y-auto" : "flex flex-col overflow-hidden",
            )}
          >
            <div
              aria-hidden
              className="bg-muted-foreground/40 mx-auto mt-2.5 h-1 w-10 shrink-0 rounded-full lg:hidden"
            />
            <div className="grid shrink-0 gap-1.5 px-5 pt-[min(1.25rem,20px)] pb-[min(1rem,16px)] sm:px-7 sm:pt-[min(1.5rem,24px)]">
              {back ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="text-muted-foreground -ms-2.5 h-7 w-fit gap-1.5 px-2"
                  onClick={back.onClick}
                >
                  <ChevronLeft aria-hidden className="size-4" />
                  {back.label}
                </Button>
              ) : null}
              <DialogTitle
                ref={titleRef}
                tabIndex={-1}
                className="pe-[min(2.5rem,48px)] text-xl leading-tight font-semibold tracking-[-0.02em] outline-none"
              >
                {title}
              </DialogTitle>
              <DialogDescription className="text-sm">{description}</DialogDescription>
              {header}
            </div>

            {children}

            {scrollHeader ? closeButton : null}
          </div>
        </StepDialogScrollContext>

        {notice}

        <div className="border-border bg-surface/55 flex shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-2 border-t px-5 py-[min(1rem,16px)] max-lg:pb-[max(min(1rem,16px),env(safe-area-inset-bottom))] sm:px-7">
          <div className="flex min-w-0 flex-[1_1_7rem] items-center">{footerStart}</div>
          <div className="ms-auto flex max-w-full min-w-0 flex-wrap justify-end gap-2">
            <DialogClose asChild>
              <Button type="button" variant="outline">
                {t("common.cancel")}
              </Button>
            </DialogClose>
            {actions}
          </div>
        </div>

        {scrollHeader ? null : closeButton}
      </DialogContent>
    </Dialog>
  );
}
