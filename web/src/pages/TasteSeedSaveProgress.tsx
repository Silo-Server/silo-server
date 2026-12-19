import { toast } from "sonner";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { SectionItem } from "@/api/types";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  TasteSeedSaveError,
  useCheckTasteSeedFavorites,
  useSubmitTasteSeed,
} from "@/hooks/queries/tasteSeed";
import { useRecordOnboardingTask } from "@/hooks/queries/onboarding";
import { numberText, useT } from "@/i18n";
import type { PickEdit } from "./tasteSeedDraft";

// An access reset clears artwork, titles and editable intent. Keep the
// outcome visible without looking up or displaying the previous cards.
export function SaveSummary({
  error,
  onClose,
}: {
  error: TasteSeedSaveError;
  onClose: () => void;
}) {
  const t = useT();
  const counts = [
    [t("web.common.toast.favorites.added"), error.added],
    [t("web.common.toast.favorites.removed"), error.removed],
    [t("web.watchTogether.hub.recentUnknown"), error.unconfirmed.length],
    [t("web.settings.historyImport.metric.skipped"), error.unsaved],
  ] as const;
  return (
    <div role="alert" className="bg-destructive/10 px-4 py-3 text-sm">
      <div className="mx-auto flex max-w-6xl flex-wrap items-center gap-3">
        {counts.map(
          ([label, count]) =>
            count > 0 && <span key={label}>{[label, numberText(count)].join(" · ")}</span>,
        )}
        <Button className="ms-auto" size="sm" variant="outline" onClick={onClose}>
          {t("web.ui.close")}
        </Button>
      </div>
    </div>
  );
}

export default function SaveProgress({
  error,
  items,
  edits,
  profile,
  lockChoices,
  onRecovered,
}: {
  error: TasteSeedSaveError;
  items: ReadonlyMap<string, SectionItem>;
  edits: ReadonlyMap<string, PickEdit>;
  profile: ProfileRequestContextSnapshot | null;
  lockChoices: (ids: readonly string[]) => void;
  onRecovered: (membership: ReadonlyMap<string, boolean>, skipped?: readonly string[]) => void;
}) {
  const t = useT();
  const check = useCheckTasteSeedFavorites(profile);
  const retry = useSubmitTasteSeed(profile);
  const recordTask = useRecordOnboardingTask();
  // An addition the recovery confirms answers the favorites task, as one the
  // first save confirmed does. A removal or a skipped title doesn't.
  const recordAdditions = (membership: ReadonlyMap<string, boolean>) => {
    for (const [id, favorite] of membership) {
      if (favorite && edits.get(id)?.picked === true) {
        void recordTask("favorites", "answered");
        return;
      }
    }
  };
  const busy = check.isPending || retry.isPending;
  // A failed request is either one removal or one batch of additions.
  const pending = error.unconfirmed;
  const removal = pending.some((id) => edits.get(id)?.picked === false);
  const missing = pending.filter((id) => !check.data?.has(id));
  const unavailable = !removal && check.isSuccess && missing.length > 0;

  function refresh() {
    check.mutate(pending, {
      onSuccess(membership) {
        recordAdditions(membership);
        if (membership.size === pending.length) onRecovered(membership);
        else if (removal) toast.error(t("web.item.toast.refreshFailed"));
      },
      onError: () => toast.error(t("web.item.toast.refreshFailed")),
    });
  }

  function retryChanges() {
    const ids = [...pending];
    // Repeat only the interrupted request. The same submission hook
    // checks access and rejects short counts, including duplicates.
    retry.mutate(removal ? { add: [], remove: ids } : { add: ids, remove: [] }, {
      onSuccess() {
        const membership = new Map(ids.map((id) => [id, !removal]));
        recordAdditions(membership);
        onRecovered(membership);
        toast.success(
          t(removal ? "web.common.toast.favorites.removed" : "web.common.toast.favorites.added"),
        );
      },
      onError(err) {
        if (err instanceof TasteSeedSaveError) {
          if (err.interrupted) lockChoices(ids);
          if (err.added) {
            // A retry repeats one request: additions, or one removal. A
            // positive count therefore confirms an addition even when the
            // server couldn't say which titles (a short count).
            void recordTask("favorites", "answered");
            toast.success(t("web.home.tasteSeed.added", { count: err.added }));
          }
          toast.error(t("web.watchTogether.hub.recentUnknown"));
        } else {
          toast.error(t("web.common.toast.favorites.updateFailed"));
        }
      },
    });
  }

  function skipMissing() {
    lockChoices(missing);
    onRecovered(check.data ?? new Map(), missing);
  }

  function group(label: string, ids: readonly string[], count = ids.length, open = false) {
    if (!count) return null;
    const summary = [label, numberText(count)].join(" · ");
    const titles = ids.flatMap((id) => items.get(id) ?? edits.get(id)?.item ?? []);
    if (titles.length !== count) return <p>{summary}</p>;
    return (
      <details open={open}>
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
            {unavailable && <p className="basis-full">{t("error.not_found")}</p>}
            {group(
              [t("web.catalog.page.favorites"), t("web.watchTogether.hub.recentUnknown")].join(
                " · ",
              ),
              missing,
              missing.length,
              removal || unavailable,
            )}
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="outline" disabled={busy} onClick={refresh}>
                {t("web.settings.sessions.refresh")}
              </Button>
              {!unavailable && (
                <Button size="sm" variant="outline" disabled={busy} onClick={retryChanges}>
                  {t(
                    removal ? "web.item.menu.removeFromFavorites" : "web.item.menu.addToFavorites",
                  )}
                </Button>
              )}
              {(unavailable || (!removal && check.isError && retry.isError)) && (
                <Button size="sm" variant="outline" disabled={busy} onClick={skipMissing}>
                  {t("web.home.tasteSeed.skip")}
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
