import { toast } from "sonner";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { SectionItem } from "@/api/types";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  type TasteSeedSaveError,
  useCheckTasteSeedFavorites,
  useSubmitTasteSeed,
} from "@/hooks/queries/tasteSeed";
import { numberText, useT } from "@/i18n";
import type { PickEdit } from "./tasteSeedDraft";

export default function SaveProgress({
  error,
  items,
  edits,
  profile,
  onRecovered,
}: {
  error: TasteSeedSaveError;
  items: ReadonlyMap<string, SectionItem>;
  edits: ReadonlyMap<string, PickEdit>;
  profile: ProfileRequestContextSnapshot | null;
  onRecovered: (membership: ReadonlyMap<string, boolean>) => void;
}) {
  const t = useT();
  const check = useCheckTasteSeedFavorites(profile);
  const retry = useSubmitTasteSeed(profile);
  const busy = check.isPending || retry.isPending;
  // A removal runs alone. A title that left the library can no longer
  // be read, but the profile can still remove it by ID.
  const id = error.unconfirmed.length === 1 ? error.unconfirmed[0] : undefined;
  const removal = id && edits.get(id)?.picked === false;

  function refresh() {
    check.mutate(error.unconfirmed, {
      onSuccess: onRecovered,
      onError: () => toast.error(t("web.item.toast.refreshFailed")),
    });
  }

  function retryRemoval(itemId: string) {
    retry.mutate(
      { add: [], remove: [itemId] },
      {
        onSuccess: () => {
          onRecovered(new Map([[itemId, false]]));
          toast.success(t("web.common.toast.favorites.removed"));
        },
        onError: () => toast.error(t("web.common.toast.favorites.updateFailed")),
      },
    );
  }

  function group(label: string, ids: readonly string[], count = ids.length) {
    if (!count) return null;
    const summary = [label, numberText(count)].join(" · ");
    const titles = ids.flatMap((id) => items.get(id) ?? edits.get(id)?.item ?? []);
    if (titles.length !== count) return <p>{summary}</p>;
    return (
      <details open={!!removal && ids === error.unconfirmed}>
        <summary className="cursor-pointer">{summary}</summary>
        <ul>
          {titles.map((item) => (
            <li key={item.content_id} dir="auto">
              {item.title}
            </li>
          ))}
        </ul>
      </details>
    );
  }

  const confirmed = [...error.confirmed];
  return (
    <div
      role="alert"
      className="bg-destructive/10 max-h-[25dvh] shrink-0 overflow-auto px-4 py-3 text-sm"
    >
      <div className="mx-auto max-w-6xl">
        {error.unconfirmed.length ? (
          <div className="flex flex-wrap items-start justify-between gap-2">
            {group(
              [t("web.catalog.page.favorites"), t("web.watchTogether.hub.recentUnknown")].join(
                " · ",
              ),
              error.unconfirmed,
            )}
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="outline" disabled={busy} onClick={refresh}>
                {t("web.settings.sessions.refresh")}
              </Button>
              {id && removal && (
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  onClick={() => retryRemoval(id)}
                >
                  {t("web.item.menu.removeFromFavorites")}
                </Button>
              )}
            </div>
          </div>
        ) : (
          <p className="font-medium">
            {readableErrorText(error.cause, t("web.home.tasteSeed.saveFailed"))}
          </p>
        )}
        {group(
          t("web.common.toast.favorites.added"),
          confirmed.flatMap(([id, saved]) => (saved ? [id] : [])),
          error.added,
        )}
        {group(
          t("web.common.toast.favorites.removed"),
          confirmed.flatMap(([id, saved]) => (saved ? [] : [id])),
          error.removed,
        )}
      </div>
    </div>
  );
}
