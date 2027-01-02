import { useEffect, useId, useRef, useState } from "react";
import { Folder, Search, TriangleAlert } from "lucide-react";

import { listAdminTvChannelIds, TV_CHANNEL_IDS_LIMIT } from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { tvSearchText, useAdminTvSources } from "@/hooks/queries/admin/tv";
import { useAccessSourceGroups } from "@/hooks/queries/admin/tvAccess";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { groupKey, type ContentGroup } from "./collectionContents";
import { useSingleFlight } from "./useGuardedEditor";

/**
 * Source groups to add to a collection, several at once and from any source:
 * kept in sync, so the source's later channels join by themselves, or added
 * once as channels of its own.
 */
export function CollectionGroupPicker({
  held,
  ownChannels,
  childProfiles,
  grantsUnread,
  disabled,
  onSync,
  onAddOnce,
}: {
  /** The groups the collection keeps in sync already. */
  held: readonly ContentGroup[];
  /** The collection's own channels. */
  ownChannels: readonly string[];
  /** How many child profiles, or with live access settings limited ones, have the collection. */
  childProfiles: number;
  /** It is granted to profiles that could not be read: any may be a child. */
  grantsUnread: boolean;
  disabled: boolean;
  onSync: (groups: ContentGroup[]) => void;
  onAddOnce: (channelIds: string[]) => void;
}) {
  const t = useT();
  const searchId = useId();
  const sourceId = useId();
  const sources = useAdminTvSources({ everyMs: false });
  const active = useLiveAccessActive();
  const [picked, setPicked] = useState<string | null>(null);
  const source = picked ?? sources.data?.[0]?.id ?? "";
  const [typed, setTyped] = useState("");
  const search = useDebounce(typed.trim(), 250);
  const read = useAccessSourceGroups(source, search, true);
  const [ticked, setTicked] = useState<readonly ContentGroup[]>([]);
  const [way, setWay] = useState<"sync" | "once">("sync");
  const [error, setError] = useState("");
  const adding = useSingleFlight();
  const isHeld = new Set(held.map(groupKey));
  const chosen = ticked.filter((group) => !isHeld.has(groupKey(group)));
  const chosenKeys = new Set(chosen.map(groupKey));
  // The channels in no group are not a group.
  const rows = (read.data?.pages ?? []).flatMap((page) => page.items).filter((row) => row.name);
  const channels = chosen.reduce((sum, group) => sum + group.channel_count, 0);

  // Closed, or a save under way: channels still being asked for are not added.
  const asking = useRef<AbortController | null>(null);
  useEffect(() => () => asking.current?.abort(), [disabled]);

  const add = () =>
    adding.run(async () => {
      setError("");
      if (way === "sync") {
        onSync(chosen);
        setTicked([]);
        return;
      }
      const asked = new AbortController();
      asking.current = asked;
      try {
        const ids: string[] = [];
        for (const group of chosen) {
          const found = await listAdminTvChannelIds(
            {
              source_id: group.source_id,
              source_group: group.group,
              enabled: true,
              listed: true,
            },
            undefined,
            asked.signal,
          );
          if (asked.signal.aborted) return;
          if (found.matching > found.ids.length) {
            setError(
              t("web.admin.tv.collections.contents.onceTooMany", {
                group: group.group,
                count_text: formatCount(found.matching),
              }),
            );
            return;
          }
          ids.push(...found.ids);
        }
        if (new Set([...ownChannels, ...ids]).size > TV_CHANNEL_IDS_LIMIT) {
          setError(
            t("web.admin.tv.collections.channelLimit", {
              limit: formatCount(TV_CHANNEL_IDS_LIMIT),
            }),
          );
          return;
        }
        onAddOnce(ids);
        setTicked([]);
      } catch (err) {
        if (asked.signal.aborted) return;
        setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });

  if (sources.data?.length === 0)
    return (
      <p className="text-muted-foreground text-sm">
        {t("web.admin.tv.collections.contents.noSources")}
      </p>
    );
  return (
    <div className="grid min-w-0 gap-3">
      <div className="flex flex-wrap gap-2">
        <div className="relative min-w-40 flex-1">
          <Label className="sr-only" htmlFor={searchId}>
            {t("web.admin.tv.collections.contents.findGroup")}
          </Label>
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            id={searchId}
            type="search"
            className="ps-9"
            autoComplete="off"
            placeholder={t("web.admin.tv.collections.contents.findGroup")}
            value={typed}
            onChange={(event) => setTyped(tvSearchText(event.target.value))}
          />
        </div>
        {(sources.data?.length ?? 0) > 1 ? (
          <div>
            <Label className="sr-only" htmlFor={sourceId}>
              {t("web.admin.tv.channels.live.source")}
            </Label>
            <Select value={source} onValueChange={setPicked}>
              <SelectTrigger id={sourceId} className="max-w-56 min-w-36">
                <SelectValue />
              </SelectTrigger>
              <SelectContent className={TOUCH_TARGETS}>
                {sources.data?.map((row) => (
                  <SelectItem key={row.id} value={row.id}>
                    {row.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        ) : null}
      </div>
      {sources.isError || read.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.collections.contents.groupsFailed")}
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => void (sources.isError ? sources.refetch() : read.refetch())}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : !read.data ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("common.loading")}
        </p>
      ) : rows.length === 0 && !read.hasNextPage ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.tv.live.field.followedGroupsNoMatch")}
        </p>
      ) : (
        <ul
          aria-label={t("web.admin.tv.collections.contents.groupList")}
          className="border-border divide-border/60 max-h-72 divide-y overflow-y-auto rounded-xl border"
        >
          {rows.map((row) => {
            const group: ContentGroup = {
              source_id: source,
              group: row.name,
              state: "following",
              channel_count: row.enabled_count,
              left_out_count: 0,
            };
            const key = groupKey(group);
            const mine = isHeld.has(key);
            return (
              <li key={key}>
                <label
                  className={
                    "flex min-h-11 items-center gap-3 px-3 py-2 " +
                    (mine ? "opacity-60" : "hover:bg-surface-hover cursor-pointer")
                  }
                >
                  <input
                    type="checkbox"
                    className="accent-primary size-4 shrink-0"
                    disabled={disabled || adding.pending || mine}
                    checked={mine || chosenKeys.has(key)}
                    onChange={(event) => {
                      setError("");
                      setTicked(
                        event.target.checked
                          ? [...chosen, group]
                          : chosen.filter((other) => groupKey(other) !== key),
                      );
                    }}
                  />
                  <Folder className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
                  <span dir="auto" className="min-w-0 flex-1 truncate text-sm font-medium">
                    {row.name}
                  </span>
                  <span className="text-muted-foreground shrink-0 text-xs">
                    {mine
                      ? t("web.admin.tv.collections.contents.alreadySynced")
                      : t("web.admin.tv.collections.contents.groupOn", {
                          count: row.enabled_count,
                          count_text: formatCount(row.enabled_count),
                        })}
                  </span>
                </label>
              </li>
            );
          })}
          {read.hasNextPage ? (
            <li className="p-2">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                disabled={read.isFetchingNextPage}
                onClick={() => void read.fetchNextPage()}
              >
                {t("web.admin.tv.collections.contents.moreGroups")}
              </Button>
            </li>
          ) : null}
        </ul>
      )}
      <RadioGroup
        value={way}
        onValueChange={(next) => setWay(next as "sync" | "once")}
        aria-label={t("web.admin.tv.collections.contents.how")}
        className="grid gap-2 sm:grid-cols-2"
      >
        <RadioCardItem
          value="sync"
          label={t("web.admin.tv.collections.contents.sync")}
          hint={t("web.admin.tv.collections.contents.syncHelp")}
        />
        <RadioCardItem
          value="once"
          label={t("web.admin.tv.collections.contents.once")}
          hint={
            chosen.length > 0
              ? t("web.admin.tv.collections.contents.onceCount", {
                  count: channels,
                  count_text: formatCount(channels),
                })
              : t("web.admin.tv.collections.contents.onceHelp")
          }
        />
      </RadioGroup>
      {way === "sync" && (childProfiles > 0 || grantsUnread) ? (
        <p className="flex items-start gap-2 text-sm">
          {active ? null : (
            <TriangleAlert className="mt-0.5 size-4 shrink-0 text-amber-500" aria-hidden="true" />
          )}
          {active
            ? t("web.admin.tv.liveAccess.collection.syncWaits")
            : grantsUnread
              ? t("web.admin.tv.builder.grants.loadFailed")
              : t("web.admin.tv.collections.contents.childWarning", {
                  count: childProfiles,
                  count_text: formatCount(childProfiles),
                })}
        </p>
      ) : null}
      {error ? (
        <p role="alert" className="text-destructive text-sm">
          {error}
        </p>
      ) : null}
      <Button
        type="button"
        className="justify-self-start"
        disabled={disabled || adding.pending || chosen.length === 0}
        onClick={() => void add()}
      >
        {t("web.admin.tv.collections.contents.addGroups", {
          count: chosen.length,
          count_text: formatCount(chosen.length),
        })}
      </Button>
    </div>
  );
}
