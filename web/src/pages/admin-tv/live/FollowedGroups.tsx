import { useId, useState } from "react";

import { TV_SOURCE_GROUP_PAGE, type AdminTvSourceGroup } from "@/api/v2/adminTvLive";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAdminTvGroupPage } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";

import { ChannelListPager } from "../ChannelListPager";
import { followedOf, MAX_FOLLOWED_GROUPS } from "./liveLogic";
import { useAdminTvSourceGroupCounts, useAdminTvSourceGroups } from "./liveQueries";
import { counted } from "./liveText";

/** A group the source follows that its last refresh did not list. */
const goneGroup = (name: string): AdminTvSourceGroup => ({
  name,
  channel_count: 0,
  present_count: 0,
  enabled_count: 0,
});

/**
 * The groups of a source, each one to follow or not: a followed group's
 * channels are turned on when the source is saved, and its new ones as they
 * arrive. `newlyFollowed` are the groups the save would follow anew, whose
 * channels that are off it says it turns on.
 */
export function FollowedGroups({
  sourceId,
  followed,
  newlyFollowed,
  onChange,
}: {
  sourceId: string;
  followed: string[];
  newlyFollowed: string[];
  onChange: (followed: string[]) => void;
}) {
  const t = useT();
  const findId = useId();
  const labelId = useId();
  const browse = useAdminTvGroupPage<string>();
  const [onlyFollowed, setOnlyFollowed] = useState(false);
  const [followedPage, setFollowedPage] = useState(1);
  const first = useAdminTvSourceGroups(sourceId);
  const complete = first.isSuccess && !first.data.nextCursor;
  const paged = !!first.data?.nextCursor || followed.length > TV_SOURCE_GROUP_PAGE;
  const following = onlyFollowed && (paged || followed.length > 0);
  const remote = !complete && !following && !!(browse.cursor || browse.q);
  const page = useAdminTvSourceGroups(sourceId, browse, remote && !browse.searching);
  const read = remote ? page : first;
  const listed = read.data?.items ?? [];
  const nameOf = (name: string) => (name === "" ? t("web.admin.tv.live.field.noGroup") : name);
  const needle = browse.typed.trim().toLocaleLowerCase(formatLocale());
  const matches = (name: string) => nameOf(name).toLocaleLowerCase(formatLocale()).includes(needle);
  const selected = new Set(followed);
  const full = followed.length >= MAX_FOLLOWED_GROUPS;

  // Followed names are bounded by the setting. They stay reachable even if a
  // refresh removes them or the source has thousands of other groups.
  const wanted = following ? followed.filter(matches) : [];
  const pages = Math.ceil(wanted.length / TV_SOURCE_GROUP_PAGE);
  const shownPage = Math.max(1, Math.min(pages, followedPage));
  const start = (shownPage - 1) * TV_SOURCE_GROUP_PAGE;
  const names = wanted.slice(start, start + TV_SOURCE_GROUP_PAGE);
  const saved = useAdminTvSourceGroupCounts(sourceId, names);
  const preview = useAdminTvSourceGroupCounts(sourceId, newlyFollowed, true);
  const fresh = new Map(preview.data?.map((row) => [row.name, row]));
  const turnsOn = (preview.data ?? []).reduce(
    (sum, row) => sum + row.channel_count - row.enabled_count,
    0,
  );
  const listedNames = new Set(listed.map((row) => row.name));
  const shown = following
    ? names.map((name) => saved.data?.find((row) => row.name === name) ?? goneGroup(name))
    : complete
      ? [
          ...listed,
          ...(paged ? [] : followed.filter((name) => !listedNames.has(name)).map(goneGroup)),
        ]
          .filter((row) => matches(row.name))
          .sort((a, b) => a.name.localeCompare(b.name, formatLocale()))
      : listed;
  const current = following && names.length ? saved : read;
  const waiting = following
    ? names.length > 0 && saved.isPending
    : read.isPending || (!complete && browse.searching);
  const next = read.data?.nextCursor;

  return (
    <div className="min-w-0 space-y-2">
      <p id={labelId} className="text-sm font-medium">
        {t("web.admin.tv.live.field.followedGroups")}
      </p>
      <p className="text-muted-foreground max-w-xl text-xs">
        {t("web.admin.tv.live.field.followedGroupsHelp")}
      </p>
      {paged || following ? (
        <div className="flex flex-wrap gap-1">
          {[false, true].map((value) => (
            <Button
              key={String(value)}
              type="button"
              size="sm"
              variant={following === value ? "secondary" : "ghost"}
              aria-pressed={following === value}
              onClick={() => {
                setOnlyFollowed(value);
                setFollowedPage(1);
                browse.search("");
              }}
            >
              {t(
                value
                  ? "web.admin.tv.live.field.followedGroups"
                  : "web.admin.tv.live.channels.allGroups",
              )}
            </Button>
          ))}
        </div>
      ) : null}
      {paged || following || listed.length + followed.length > 8 || browse.typed !== "" ? (
        <div className="max-w-sm space-y-1.5">
          <Label htmlFor={findId} className="sr-only">
            {t("web.admin.tv.live.field.followedGroupsFind")}
          </Label>
          <Input
            id={findId}
            type="search"
            value={browse.typed}
            maxLength={200}
            placeholder={t("web.admin.tv.live.field.followedGroupsFind")}
            onChange={(event) => {
              setFollowedPage(1);
              browse.search(event.target.value);
            }}
          />
        </div>
      ) : null}
      <div
        role="group"
        aria-labelledby={labelId}
        className="border-border/70 max-h-80 max-w-xl overflow-y-auto rounded-lg border"
      >
        {current.isError ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 p-3 text-sm">
            {t("web.admin.tv.live.field.followedGroupsLoadFailed")}
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => void current.refetch()}
            >
              {t("common.retry")}
            </Button>
          </div>
        ) : waiting ? (
          <p role="status" className="text-muted-foreground p-3 text-sm">
            {t("common.loading")}
          </p>
        ) : !following && !needle && complete && shown.length === 0 ? (
          <p className="text-muted-foreground p-3 text-sm">
            {t("web.admin.tv.live.field.followedGroupsNone")}
          </p>
        ) : shown.length === 0 ? (
          <p className="text-muted-foreground p-3 text-sm">
            {t("web.admin.tv.live.field.followedGroupsNoMatch")}
          </p>
        ) : (
          <ul className="divide-border/70 divide-y">
            {shown.map((listedRow) => {
              const row = fresh.get(listedRow.name) ?? listedRow;
              const isFollowed = selected.has(row.name);
              // A group whose channels a refresh marked absent is still counted, but not listed
              // now; a followed group the source no longer has is a row of its own, counting none.
              return (
                <li key={row.name}>
                  <label className="flex min-h-11 cursor-pointer items-center gap-3 px-3 py-2">
                    <Checkbox
                      checked={isFollowed}
                      disabled={!isFollowed && full}
                      aria-label={nameOf(row.name)}
                      onCheckedChange={(checked) =>
                        onChange(
                          followedOf(
                            checked === true
                              ? [...followed, row.name]
                              : followed.filter((name) => name !== row.name),
                          ),
                        )
                      }
                    />
                    <span className="min-w-0 flex-1 truncate text-sm" dir="auto">
                      {nameOf(row.name)}
                    </span>
                    <span className="text-muted-foreground shrink-0 text-xs">
                      {row.present_count > 0
                        ? t("web.admin.tv.live.field.followedGroupCount", {
                            ...counted(row.channel_count),
                            on_text: row.enabled_count.toLocaleString(formatLocale()),
                          })
                        : t("web.admin.tv.live.field.followedGroupGone")}
                    </span>
                  </label>
                </li>
              );
            })}
          </ul>
        )}
      </div>
      {following ? (
        pages > 1 ? (
          <ChannelListPager
            page={shownPage}
            pages={pages}
            settled={!waiting}
            label={t("web.admin.tv.live.field.followedGroups")}
            onPrevious={() => setFollowedPage(shownPage - 1)}
            onNext={shownPage < pages ? () => setFollowedPage(shownPage + 1) : undefined}
          />
        ) : null
      ) : browse.page > 1 || next ? (
        <ChannelListPager
          page={browse.page}
          settled={!waiting}
          label={t("web.admin.tv.live.field.followedGroups")}
          onPrevious={browse.previous}
          onNext={next && !waiting ? () => browse.next(next) : undefined}
        />
      ) : null}
      {full ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.tv.live.field.followedGroupsLimit", counted(MAX_FOLLOWED_GROUPS))}
        </p>
      ) : null}
      {preview.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.live.field.followedGroupsLoadFailed")}
          <Button type="button" variant="outline" size="sm" onClick={() => void preview.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : turnsOn > 0 ? (
        <p role="status" className="text-sm">
          {t("web.admin.tv.live.field.followedGroupsTurnsOn", counted(turnsOn))}
        </p>
      ) : null}
    </div>
  );
}
