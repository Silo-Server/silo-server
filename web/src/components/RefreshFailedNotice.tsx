import { V2TimeoutError } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

interface RefreshFailedNoticeProps {
  /** What failed, e.g. "Couldn't refresh this library." */
  message: string;
  error: unknown;
  onRetry: () => void;
  retrying?: boolean;
  /** Pin the notice while the page scrolls. "library" clears a library's
   * header, which sticks on wide screens. */
  sticky?: "page" | "library";
  className?: string;
}

// Below the top bar on phones and tablets, and on wide screens at the top of
// the page or below a library's header. Every offset starts below the
// impersonation banner when one shows. The blur keeps posters scrolling
// underneath from showing through the text.
const STICKY_CLASS =
  "sticky top-[calc(5rem+var(--impersonation-banner-height))] z-20 backdrop-blur";
const STICKY_WIDE_TOP = {
  page: "lg:top-[calc(0.5rem+var(--impersonation-banner-height))]",
  library: "lg:top-[calc(5.5rem+var(--impersonation-banner-height))]",
};

/**
 * An inline notice for a read that failed while earlier data stays on
 * screen, such as a failed background refetch. The page keeps what it has;
 * the notice says so and offers Try again.
 */
export default function RefreshFailedNotice({
  message,
  error,
  onRetry,
  retrying = false,
  sticky,
  className,
}: RefreshFailedNoticeProps) {
  const t = useT();
  return (
    <div
      role="alert"
      // A pinned notice covers the top of the page like a sticky header, so a
      // grid's jump lands its row below it (ItemGrid's stickyHeaderInset).
      data-sticky-header={sticky ? "" : undefined}
      className={cn(
        "surface-panel flex flex-wrap items-center justify-between gap-3 rounded-[1.4rem] border-0 px-5 py-4",
        sticky && [STICKY_CLASS, STICKY_WIDE_TOP[sticky]],
        className,
      )}
    >
      <p className="text-muted-foreground text-sm">
        {error instanceof V2TimeoutError
          ? t("web.common.ui.refreshFailed.timeout", { message })
          : message}
      </p>
      <Button type="button" variant="outline" size="sm" onClick={onRetry} disabled={retrying}>
        {t("common.tryAgain")}
      </Button>
    </div>
  );
}

export function CatalogPageNotice({
  error = null,
  onRetry,
}: {
  error?: unknown;
  onRetry: () => void;
}) {
  const t = useT();
  return (
    <RefreshFailedNotice
      sticky="page"
      message={t("web.library.browse.someItemsFailed")}
      error={error}
      onRetry={onRetry}
    />
  );
}
