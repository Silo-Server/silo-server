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
  className?: string;
}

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
  className,
}: RefreshFailedNoticeProps) {
  const t = useT();
  return (
    <div
      role="alert"
      className={cn(
        "surface-panel flex flex-wrap items-center justify-between gap-3 rounded-[1.4rem] border-0 px-5 py-4",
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

export function PausedCatalogPage({ onRetry }: { onRetry: () => void }) {
  const t = useT();
  return (
    <RefreshFailedNotice
      className="sticky top-20 z-20"
      message={t("web.library.browse.someItemsFailed")}
      error={null}
      onRetry={onRetry}
    />
  );
}
