import { useId } from "react";
import { Link } from "react-router";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import { Badge } from "@/components/ui/badge";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_HIT_AREA } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { formatCount } from "@/lib/numberFormat";

import { PanelSummary } from "./PanelSummary";
import { groupKey, type GroupRef } from "./collectionContents";
import { RefusableSection, TvFieldError } from "./tvPresentation";

/**
 * Which TV collections list the channel, ticked on the channel's own page.
 * A collection it joins takes it at its end; the order inside a collection is
 * arranged on the collection's page.
 */
export function ChannelCollectionsPanel({
  value,
  onChange,
  collections,
  loading,
  failed,
  disabled,
  error,
  group,
  saved = [],
}: {
  /** The ids of the collections the channel is in. */
  value: readonly string[];
  onChange: (ids: string[]) => void;
  collections: readonly AdminTvCollection[] | undefined;
  loading: boolean;
  failed: boolean;
  disabled: boolean;
  /** The server's refusal of the last save. */
  error?: string;
  /** The source group a live channel is in: a collection that keeps it in sync has it from there. */
  group?: GroupRef;
  /** The collections it was in when the page was read. */
  saved?: readonly string[];
}) {
  const t = useT();
  const errorId = useId();
  const active = useLiveAccessActive();
  const chosen = new Set(value);
  // A collection made or deleted elsewhere since the list was read: an id the
  // list does not know stays ticked, so saving never drops it unseen.
  const unknown = value.filter((id) => !collections?.some((collection) => collection.id === id));

  return (
    <RefusableSection
      className="surface-panel group rounded-2xl p-4 sm:p-5"
      refused={error !== undefined}
    >
      <PanelSummary
        large
        title={t("web.admin.tv.builder.memberships.groupTitle")}
        facts={[
          value.length === 0
            ? t("web.admin.tv.builder.memberships.inNone")
            : joinList(
                value.map(
                  (id) =>
                    collections?.find((collection) => collection.id === id)?.name ??
                    t("web.admin.tv.builder.memberships.unknown", { id }),
                ),
              ),
        ]}
      />
      <p className="text-muted-foreground mt-2 mb-4 text-[0.8125rem]">
        {t(
          active
            ? "web.admin.tv.liveAccess.who.collectionsHelp"
            : "web.admin.tv.builder.memberships.groupHelp",
        )}
        <Link
          className={cn("text-foreground ms-1.5 underline underline-offset-2", TOUCH_HIT_AREA)}
          to="/admin/live/collections"
        >
          {t("web.admin.tv.builder.memberships.manage")}
        </Link>
      </p>
      {failed ? (
        <p role="alert" className="text-destructive text-sm">
          {t("web.admin.tv.builder.memberships.loadFailed")}
        </p>
      ) : loading && !collections ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("common.loading")}
        </p>
      ) : (collections ?? []).length === 0 && unknown.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.tv.builder.memberships.noGroups")}
        </p>
      ) : (
        <fieldset disabled={disabled} className="min-w-0">
          <legend className="sr-only">{t("web.admin.tv.builder.memberships.groupTitle")}</legend>
          <ul className="grid max-w-xl gap-2">
            {(collections ?? []).map((collection) => {
              // Left out on the collection's page, it can be added from here.
              const synced =
                group !== undefined &&
                saved.includes(collection.id) &&
                collection.groups.some((held) => groupKey(held) === groupKey(group));
              return (
                <li key={collection.id} className="min-w-0">
                  <label
                    className={cn(
                      "border-border has-focus-visible:ring-ring/60 flex h-full min-h-11 items-center gap-3 rounded-xl border px-3.5 py-2.5 has-focus-visible:ring-2",
                      synced ? "opacity-80" : "hover:bg-surface-hover cursor-pointer",
                    )}
                  >
                    <input
                      type="checkbox"
                      className="accent-primary size-4 shrink-0"
                      disabled={synced}
                      checked={chosen.has(collection.id)}
                      onChange={(event) =>
                        onChange(
                          event.target.checked
                            ? [...value, collection.id]
                            : value.filter((id) => id !== collection.id),
                        )
                      }
                    />
                    {/* The badges move under a name they leave too little room for. */}
                    <span className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1.5">
                      <span className="min-w-0 flex-auto">
                        <span dir="auto" className="block truncate text-sm font-medium">
                          {collection.name}
                        </span>
                        <span className="text-muted-foreground block text-xs">
                          {t("web.admin.tv.collections.card.channels", {
                            count: collection.channel_count,
                            count_text: formatCount(collection.channel_count),
                          })}
                        </span>
                      </span>
                      <span className="flex min-w-0 flex-wrap gap-1.5 wrap-anywhere">
                        {synced ? (
                          <Badge variant="outline">
                            {t("web.admin.tv.collections.card.syncedGroup", { group: group.group })}
                          </Badge>
                        ) : null}
                        <Badge variant={collection.default_visible ? "secondary" : "outline"}>
                          {active
                            ? t(
                                collection.default_visible
                                  ? "web.admin.tv.liveAccess.collections.filter"
                                  : "web.admin.tv.liveAccess.collections.noFilter",
                              )
                            : collection.default_visible
                              ? t("web.admin.tv.collections.filter.shown")
                              : t("web.admin.tv.collections.filter.limited")}
                        </Badge>
                      </span>
                    </span>
                  </label>
                </li>
              );
            })}
            {unknown.map((id) => (
              <li key={id}>
                <label className="border-border flex min-h-11 cursor-pointer items-center gap-3 rounded-xl border px-3.5 py-2.5">
                  <input
                    type="checkbox"
                    className="accent-primary size-4 shrink-0"
                    checked
                    onChange={() => onChange(value.filter((other) => other !== id))}
                  />
                  <span className="text-sm">
                    {t("web.admin.tv.builder.memberships.unknown", { id })}
                  </span>
                </label>
              </li>
            ))}
          </ul>
        </fieldset>
      )}
      <TvFieldError id={errorId}>{error}</TvFieldError>
    </RefusableSection>
  );
}
