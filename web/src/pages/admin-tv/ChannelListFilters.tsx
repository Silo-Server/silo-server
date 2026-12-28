import { Search, SlidersHorizontal } from "lucide-react";
import { useId, useState, type ReactNode } from "react";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminTvGroupNames, useAdminTvGroupPage } from "@/hooks/queries/admin/tv";
import { useT, type MessageKey } from "@/i18n";

import { useAdminTvSourceGroups } from "./live/liveQueries";
import { SourceGroupPicker } from "./live/SourceGroupPicker";
import { CHANNEL_SORTS, CHANNEL_STATES, type ChannelSort, type ChannelState } from "./channelList";

/** The menus' own values for "not narrowed" and for what is no id. */
export const ALL_COLLECTIONS = "__all";
export const NO_COLLECTION = "__none";
export const ALL_ORIGINS = "__all";
export const SCHEDULED_ORIGIN = "__scheduled";
export const LIVE_ORIGIN = "__live";

const STATE_LABEL: Record<ChannelState, MessageKey> = {
  all: "web.admin.tv.builder.list.stateAll",
  on: "web.admin.tv.builder.list.stateOn",
  off: "web.admin.tv.builder.list.stateOff",
  noRule: "web.admin.tv.builder.list.stateNoRule",
  sourceOff: "web.admin.tv.channels.live.sourceOff",
  shared: "web.admin.tv.builder.list.stateShared",
};

const SORT_LABEL: Record<ChannelSort, MessageKey> = {
  number: "web.admin.tv.channels.sort.number",
  name: "web.admin.tv.channels.sort.name",
  newest: "web.admin.tv.channels.sort.newest",
  oldest: "web.admin.tv.channels.sort.oldest",
};

/** The groups of the source the list is narrowed to, to narrow it to one of them. */
function OriginGroup({
  sourceId,
  value,
  onChange,
}: {
  sourceId: string;
  value: string | null;
  onChange: (group: string | null) => void;
}) {
  const browse = useAdminTvGroupPage<string>();
  const read = useAdminTvSourceGroups(sourceId, browse, !browse.searching);
  const next = read.data?.nextCursor;
  return (
    <SourceGroupPicker
      value={value}
      onChange={onChange}
      // The channels in no group are not a group a list is narrowed to.
      groups={(read.data?.items ?? []).map((group) => group.name).filter(Boolean)}
      browse={browse}
      nextCursor={next}
      loading={browse.searching || read.isPending}
      searchable={browse.typed !== "" || browse.searching || browse.page > 1 || Boolean(next)}
    />
  );
}

/** The groups of every live source, by name: two sources can have one alike. */
function AnyGroup({
  value,
  onChange,
}: {
  value: string | null;
  onChange: (group: string | null) => void;
}) {
  const groups = useAdminTvGroupNames();
  return (
    <SourceGroupPicker
      value={value}
      onChange={onChange}
      groups={groups.data ?? []}
      browse={groups}
      nextCursor={groups.nextCursor}
      loading={groups.isPending}
      searchable={
        groups.typed !== "" || groups.searching || groups.page > 1 || Boolean(groups.nextCursor)
      }
    />
  );
}

/**
 * What the admin channel list is searched, ordered and narrowed by. Every
 * choice here is sent to the server; none is applied to rows on the page.
 */
export function ChannelListFilters({
  search,
  onSearch,
  sort,
  onSort,
  state,
  onState,
  collection,
  onCollection,
  collections,
  origin,
  onOrigin,
  sources,
  group,
  onGroup,
  searchLabel,
  extra,
  open = false,
}: {
  search: string;
  onSearch: (search: string) => void;
  /** Left out where the list has one order. */
  sort?: ChannelSort;
  onSort?: (sort: ChannelSort) => void;
  state: ChannelState;
  onState: (state: ChannelState) => void;
  /** A collection's id, or ALL_COLLECTIONS, or NO_COLLECTION. */
  collection: string;
  onCollection: (collection: string) => void;
  collections: readonly Pick<AdminTvCollection, "id" | "name">[];
  /** A live source's id, or ALL_ORIGINS, SCHEDULED_ORIGIN or LIVE_ORIGIN. */
  origin: string;
  onOrigin: (origin: string) => void;
  sources: readonly { id: string; name: string }[];
  /** The group the list is narrowed to, of that live source or of any; null for none. */
  group: string | null;
  onGroup: (group: string | null) => void;
  /** What the search box is called, where it is not the Channels page's. */
  searchLabel?: string;
  /** Another choice, always in sight beside the search. */
  extra?: ReactNode;
  /** Every choice is always in sight, with no button to show or hide them. */
  open?: boolean;
}) {
  const t = useT();
  const searchText = searchLabel ?? t("web.admin.tv.channels.search");
  const oneSource = ![ALL_ORIGINS, LIVE_ORIGIN, SCHEDULED_ORIGIN].includes(origin);
  const searchId = useId();
  const panelId = useId();
  const [expanded, setExpanded] = useState(false);
  const limited =
    collection !== ALL_COLLECTIONS ||
    (sort !== undefined && sort !== "number") ||
    state !== "all" ||
    oneSource ||
    group !== null;
  const modes = [
    [ALL_ORIGINS, "web.admin.tv.builder.list.stateAll"],
    [SCHEDULED_ORIGIN, "web.admin.tv.setup.library"],
    [LIVE_ORIGIN, "web.admin.tv.setup.live"],
  ] as const;

  const sortId = useId();
  const collectionId = useId();
  const originId = useId();
  return (
    <search className="grid gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <div
          role="group"
          aria-label={t("web.admin.tv.channels.live.source")}
          className="bg-muted/60 order-last flex w-full rounded-xl p-1 @min-[38rem]/channels:order-first @min-[38rem]/channels:w-auto"
        >
          {modes.map(([value, key]) => (
            <Button
              key={value}
              type="button"
              size="sm"
              className="flex-1"
              variant={origin === value ? "secondary" : "ghost"}
              aria-pressed={origin === value}
              onClick={() => onOrigin(value)}
            >
              {t(key)}
            </Button>
          ))}
        </div>
        <div className="relative min-w-32 flex-1">
          <Label className="sr-only" htmlFor={searchId}>
            {searchText}
          </Label>
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            className="ps-9"
            placeholder={searchText}
            id={searchId}
            type="search"
            value={search}
            autoComplete="off"
            // What the server reads of a search.
            maxLength={200}
            onChange={(event) => onSearch(event.target.value)}
          />
        </div>
        {extra}
        {open ? null : (
          <Button
            type="button"
            variant={limited ? "secondary" : "outline"}
            aria-expanded={expanded}
            aria-controls={panelId}
            onClick={() => setExpanded(!expanded)}
          >
            <SlidersHorizontal aria-hidden="true" />
            {t("web.admin.tv.setup.filters")}
            {limited && <span className="bg-primary size-1.5 rounded-full" />}
          </Button>
        )}
      </div>
      <div
        id={panelId}
        hidden={!open && !expanded}
        className="surface-panel flex flex-wrap items-end gap-3 rounded-xl p-3"
      >
        {sort !== undefined && onSort ? (
          <div className="space-y-1.5">
            <Label htmlFor={sortId}>{t("web.admin.tv.channels.sort.label")}</Label>
            <Select value={sort} onValueChange={(next) => onSort(next as ChannelSort)}>
              <SelectTrigger id={sortId} className="w-auto max-w-full min-w-44">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {CHANNEL_SORTS.map((option) => (
                  <SelectItem key={option} value={option}>
                    {t(SORT_LABEL[option])}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        ) : null}
        <div className="space-y-1.5">
          <Label htmlFor={originId}>{t("web.admin.tv.channels.live.source")}</Label>
          <Select value={origin} onValueChange={onOrigin}>
            <SelectTrigger id={originId} className="w-auto max-w-full min-w-44">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_ORIGINS}>{t("web.admin.tv.channels.all")}</SelectItem>
              <SelectItem value={SCHEDULED_ORIGIN}>
                {t("web.admin.tv.channels.origin.scheduled")}
              </SelectItem>
              <SelectItem value={LIVE_ORIGIN}>{t("web.admin.tv.channels.origin.live")}</SelectItem>
              {sources.map((source) => (
                <SelectItem key={source.id} value={source.id}>
                  {source.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        {/* A scheduled channel is in no source's group. */}
        {sources.length > 0 && origin !== SCHEDULED_ORIGIN ? (
          <div className="space-y-1.5">
            <span className="block text-sm leading-none font-medium" aria-hidden="true">
              {t("web.admin.tv.live.channels.group")}
            </span>
            {oneSource ? (
              <OriginGroup key={origin} sourceId={origin} value={group} onChange={onGroup} />
            ) : (
              <AnyGroup value={group} onChange={onGroup} />
            )}
          </div>
        ) : null}
        <div className="space-y-1.5">
          <Label htmlFor={collectionId}>{t("web.admin.tv.builder.list.filterCollection")}</Label>
          <Select value={collection} onValueChange={onCollection}>
            <SelectTrigger id={collectionId} className="w-auto max-w-full min-w-44">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_COLLECTIONS}>
                {t("web.admin.tv.builder.list.allCollections")}
              </SelectItem>
              {collections.map((row) => (
                <SelectItem key={row.id} value={row.id}>
                  {row.name}
                </SelectItem>
              ))}
              <SelectItem value={NO_COLLECTION}>
                {t("web.admin.tv.builder.list.noCollection")}
              </SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div
          role="group"
          aria-label={t("web.admin.tv.builder.list.filterState")}
          className="border-border flex flex-wrap gap-0.5 rounded-lg border p-0.5"
        >
          {CHANNEL_STATES.map((option) => (
            <Button
              key={option}
              type="button"
              size="sm"
              variant={state === option ? "secondary" : "ghost"}
              aria-pressed={state === option}
              onClick={() => onState(option)}
            >
              {t(STATE_LABEL[option])}
            </Button>
          ))}
        </div>
      </div>
    </search>
  );
}
