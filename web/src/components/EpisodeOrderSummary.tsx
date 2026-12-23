import { useIsMutating } from "@tanstack/react-query";
import { Info, Loader2 } from "lucide-react";
import { episodeOrderSaveKey, useEpisodeOrder } from "@/hooks/queries/episodeOrder";
import { useT } from "@/i18n";
import { episodeOrderSummary } from "@/lib/seriesOrdering";

/**
 * The series page note naming the show's episode order, with a link that
 * opens the dialog, or a spinner while a saved order renumbers the series.
 * Shown to admins and metadata curators.
 */
export default function EpisodeOrderSummary({
  contentId,
  onChange,
  disabled,
}: {
  contentId: string;
  onChange: () => void;
  disabled?: boolean;
}) {
  const t = useT();
  const { data } = useEpisodeOrder(contentId, false);
  const renumbering = useIsMutating({ mutationKey: episodeOrderSaveKey(contentId) }) > 0;
  if (!data) return null;
  const summary = episodeOrderSummary(t, data);
  return (
    <div className="text-muted-foreground flex flex-wrap items-center gap-2 text-xs">
      <Info className="size-3.5" aria-hidden="true" />
      <span>{t("web.item.episodeOrder.summary", { summary })}</span>
      {renumbering ? (
        <span role="status" className="flex items-center gap-1 font-medium">
          <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />
          {t("web.item.episodeOrder.renumbering")}
        </span>
      ) : (
        <button
          type="button"
          onClick={onChange}
          disabled={disabled}
          className="text-primary -my-1 rounded px-1 py-1 font-medium enabled:hover:underline disabled:opacity-50"
        >
          {t("web.item.episodeOrder.change")}
        </button>
      )}
    </div>
  );
}
