import { useEffect, useRef, type ReactNode } from "react";
import { ChevronLeft, CircleAlert, SearchX } from "lucide-react";

import { Button } from "@/components/ui/button";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { useT } from "@/i18n";
import { hasEarlierEntry } from "@/lib/navigationHistory";

interface PageUnavailableProps {
  title: string;
  /** Omitted when the title already says everything there is to say. */
  description?: string;
  /**
   * Set when the read failed rather than came back missing: the page leads
   * with Try again, and the icon reads as an error instead of a miss.
   */
  onRetry?: () => void;
  retrying?: boolean;
  /** Take focus when this screen interrupts an open form or menu. */
  autoFocusRetry?: boolean;
  /** Page-specific ways forward, placed between Back and Go home. */
  children?: ReactNode;
}

/**
 * Stands in for a page whose subject cannot be shown, so the viewer always has
 * a way on: Back when there is an in-app entry behind them, and Go home.
 */
export default function PageUnavailable({
  title,
  description,
  onRetry,
  retrying = false,
  autoFocusRetry = false,
  children,
}: PageUnavailableProps) {
  const t = useT();
  const navigate = useViewTransitionNavigate();
  // A cold entry — a shared link, a reload — has nothing behind it to go back to.
  const canGoBack = hasEarlierEntry();
  const retryButton = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!autoFocusRetry || retrying) return;
    // Radix restores focus to the previous trigger after its portal closes.
    const timer = window.setTimeout(() => retryButton.current?.focus(), 0);
    return () => window.clearTimeout(timer);
  }, [autoFocusRetry, retrying]);
  const Icon = onRetry ? CircleAlert : SearchX;

  return (
    <div className="page-shell flex min-h-[60dvh] flex-col items-center justify-center gap-6 py-16 text-center">
      <Icon aria-hidden="true" className="text-muted-foreground/50 size-10" />
      <div className="space-y-2">
        <h1 className="text-xl font-semibold tracking-tight sm:text-2xl">{title}</h1>
        {description && (
          <p className="text-muted-foreground mx-auto max-w-md text-sm">{description}</p>
        )}
      </div>
      <div className="flex flex-wrap items-center justify-center gap-3">
        {onRetry && (
          <Button type="button" onClick={onRetry} disabled={retrying} ref={retryButton}>
            {t("common.tryAgain")}
          </Button>
        )}
        {canGoBack && (
          <Button
            type="button"
            variant={onRetry ? "outline" : "default"}
            onClick={() => navigate(-1)}
          >
            <ChevronLeft />
            {t("common.back")}
          </Button>
        )}
        {children}
        <Button asChild variant={onRetry || canGoBack ? "outline" : "default"}>
          <ViewTransitionLink to="/">{t("web.shell.pageUnavailable.goHome")}</ViewTransitionLink>
        </Button>
      </div>
    </div>
  );
}
