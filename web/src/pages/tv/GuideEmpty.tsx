import { Tv } from "lucide-react";
import type { TVProgramKind } from "@/api/v2/tv";
import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { isInvalidTVCursor } from "@/api/v2/tv";
import { isSearchRefused } from "@/lib/tv/search";

/** Which channels a Live TV view was asked for. */
export interface GuideFilter {
  collectionId?: string;
  favoritesOnly: boolean;
  includePersonal?: boolean;
  personalOnly?: boolean;
  channelVisibility?: boolean;
  /** One of the lineup's groups, by name; with a collection or favorites, the channels in both. */
  group?: string;
  /** Only the channels with a program of this kind on now. */
  kind?: TVProgramKind;
  /** What the viewer typed in the search box. */
  search: string;
}

const PANEL =
  "border-border bg-card flex min-h-64 flex-col items-center justify-center gap-2 rounded-2xl border px-6 py-10 text-center";

/** A Live TV view with no channel to show, and why. */
export function GuideEmpty({
  filter,
  onAllGroups,
  onAllKinds,
  onClearSearch,
}: {
  filter: GuideFilter;
  /** Shows programs of every kind again. */
  onAllKinds?: () => void;
  /** Shows every group again: the way out of a group that has no channels. */
  onAllGroups?: () => void;
  onClearSearch?: () => void;
}) {
  const t = useT();
  const kind = filter.search.trim()
    ? "search"
    : filter.kind
      ? "kind"
      : // A group with nothing in it, or nothing of the collection or favorites it is narrowed with.
        filter.group
        ? filter.favoritesOnly || filter.collectionId
          ? "groupWith"
          : "group"
        : filter.favoritesOnly
          ? "favorites"
          : filter.collectionId
            ? "collection"
            : filter.personalOnly
              ? "mine"
              : filter.channelVisibility
                ? "managed"
                : "none";
  const text = {
    search: ["web.tv.search.empty.title", "web.tv.search.empty.body"],
    kind: ["web.tv.typeFilter.empty.title", "web.tv.typeFilter.empty.body"],
    favorites: ["web.tv.guide.emptyFavorites.title", "web.tv.guide.emptyFavorites.body"],
    collection: ["web.tv.guide.emptyCollection.title", "web.tv.guide.emptyCollection.body"],
    group: ["web.tv.groups.empty.title", "web.tv.groups.empty.body"],
    // The group may be full of channels: none of them is in the other choice.
    groupWith: ["web.tv.groups.emptyWith.title", "web.tv.groups.emptyWith.body"],
    mine: ["web.tv.personal.emptyMine", "web.tv.personal.emptyMineHelp"],
    managed: ["web.tv.personal.empty", "web.tv.personal.emptyHelp"],
    none: ["web.tv.guide.empty.title", "web.tv.guide.empty.body"],
  } as const;
  return (
    <div className={PANEL}>
      <Tv aria-hidden="true" className="text-muted-foreground/60 size-9" />
      <p className="text-base font-semibold">{t(text[kind][0])}</p>
      <p className="text-muted-foreground max-w-sm text-sm">{t(text[kind][1])}</p>
      {kind === "search" && onClearSearch ? (
        <Button type="button" variant="outline" className="mt-2" onClick={onClearSearch}>
          {t("web.tv.search.clear")}
        </Button>
      ) : null}
      {kind === "kind" && onAllKinds ? (
        <Button type="button" variant="outline" className="mt-2" onClick={onAllKinds}>
          {t("web.tv.typeFilter.all")}
        </Button>
      ) : null}
      {(kind === "group" || kind === "groupWith") && onAllGroups ? (
        <Button type="button" variant="outline" className="mt-2" onClick={onAllGroups}>
          {t("web.tv.groups.all")}
        </Button>
      ) : null}
    </div>
  );
}

/**
 * A Live TV read that failed, with the way to ask again. The server's own
 * sentence says why, except for a refused cursor: that one is about how the
 * pages of a read are fetched, which means nothing to a viewer, so the page
 * says what it could not load instead. A search the server refused cannot be
 * asked again: it offers to clear it.
 */
export function GuideError({
  error,
  fallback,
  onRetry,
  onClearSearch,
  compact = false,
}: {
  compact?: boolean;
  error: unknown;
  fallback: string;
  onRetry: () => void;
  /** Empties the search box: the way out when the search itself was refused. */
  onClearSearch?: () => void;
}) {
  const t = useT();
  if (onClearSearch && isSearchRefused(error))
    return (
      <div role="alert" className={PANEL}>
        <p className="text-base font-semibold">{t("web.tv.search.refused.title")}</p>
        <p className="text-muted-foreground max-w-sm text-sm">{t("web.tv.search.refused.body")}</p>
        <Button type="button" variant="outline" className="mt-2" onClick={onClearSearch}>
          {t("web.tv.search.clear")}
        </Button>
      </div>
    );
  return (
    <div
      role="alert"
      className={
        compact
          ? "border-border bg-card mx-auto flex max-w-lg flex-wrap items-center justify-center gap-3 rounded-xl border p-3 text-center shadow-lg"
          : PANEL
      }
    >
      <p className="text-sm font-medium">
        {isInvalidTVCursor(error) ? fallback : v2ErrorText(error, fallback)}
      </p>
      <Button type="button" variant="outline" onClick={onRetry}>
        {t("common.tryAgain")}
      </Button>
    </div>
  );
}
