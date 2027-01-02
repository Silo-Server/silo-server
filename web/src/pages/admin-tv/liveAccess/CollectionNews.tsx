import { useState } from "react";
import { toast } from "sonner";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import { allowCollectionChannels } from "@/api/v2/adminTvLiveAccess";
import { LiveAccessReviewDeclined } from "@/api/v2/liveAccessReview";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { useLiveAccessSubjects, useRefreshLiveAccess } from "@/hooks/queries/admin/liveAccess";
import { useAdminTvSources } from "@/hooks/queries/admin/tv";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import type { CollectionContents } from "../collectionContents";
import { useSingleFlight } from "../useGuardedEditor";
import { ReplaceMissingGroup } from "./ReplaceMissingGroup";

/**
 * What needs an administrator's answer on a collection: playlist channels that
 * wait for kids and limited profiles, and playlist groups that are gone.
 */
export function CollectionNews({
  collection,
  contents,
  edited,
  disabled,
  onLeaveOut,
  onReplaceGroup,
}: {
  collection: AdminTvCollection;
  /** As the page holds it, edits that are not saved included. */
  contents: CollectionContents;
  /** They hold edits that are not saved: what would be allowed is not what shows. */
  edited: boolean;
  disabled: boolean;
  /** Edits of the page, saved with it. */
  onLeaveOut: (channelId: string) => void;
  onReplaceGroup: (
    gone: CollectionContents["groups"][number],
    next: { group: string; channels: number } | null,
  ) => void;
}) {
  const t = useT();
  const asked = useLiveAccessSubjects({ collectionId: collection.id, access: "has" }).data
    ?.pages[0];
  const sources = useAdminTvSources({ everyMs: false });
  const refresh = useRefreshLiveAccess();
  const allowing = useSingleFlight();
  const [error, setError] = useState("");
  const out = new Set([...contents.leftOut, ...contents.channelIds]);
  const waiting = (asked?.channel_details ?? []).filter((channel) => !out.has(channel.id));
  const unnamed = (asked?.waiting.count ?? 0) - (asked?.channel_details.length ?? 0);
  const count = waiting.length + unnamed;
  const gone = contents.groups.filter((group) => group.state === "group_missing");
  const affected = asked?.items.map((item) => item.name) ?? [];
  if (count === 0 && gone.length === 0) return null;

  const allow = (ids: string[]) =>
    allowing.run(async () => {
      setError("");
      try {
        await allowCollectionChannels(collection.id, ids);
        toast.success(t("web.admin.tv.liveAccess.editor.saved"));
      } catch (cause) {
        if (!(cause instanceof LiveAccessReviewDeclined))
          setError(readableErrorText(cause, t("web.admin.tv.liveAccess.editor.saveFailed")));
      }
      void refresh();
    });
  const off = disabled || allowing.pending;
  const held = edited || off;

  return (
    <section className={cn("surface-panel space-y-3 rounded-2xl p-4 sm:p-5", TOUCH_TARGETS)}>
      {gone.map((group) => (
        <ReplaceMissingGroup
          key={`${group.source_id}/${group.group}`}
          sourceId={group.source_id}
          sourceName={sources.data?.find((source) => source.id === group.source_id)?.name}
          group={group.group}
          disabled={off}
          onReplace={(name, channels) => onReplaceGroup(group, { group: name, channels })}
          onRemove={() => onReplaceGroup(group, null)}
        >
          {affected.length > 0 ? (
            <p className="text-muted-foreground wrap-anywhere">
              {t("web.admin.tv.liveAccess.collection.affects", {
                names:
                  (asked?.has ?? 0) > affected.length
                    ? t("web.admin.tv.liveAccess.review.more", {
                        names: joinList(affected),
                        count_text: numberText((asked?.has ?? 0) - affected.length),
                      })
                    : joinList(affected),
              })}
            </p>
          ) : null}
        </ReplaceMissingGroup>
      ))}
      {count > 0 ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-3">
            <h2 className="text-base font-semibold">
              {t("web.admin.tv.liveAccess.collection.waitingTitle", {
                count,
                count_text: numberText(count),
              })}
            </h2>
            {waiting.length > 1 ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={held}
                onClick={() => void allow(waiting.map((channel) => channel.id))}
              >
                {t("web.admin.tv.liveAccess.collection.allowThese", {
                  count_text: numberText(waiting.length),
                })}
              </Button>
            ) : null}
          </div>
          <p className="text-muted-foreground text-sm">
            {t("web.admin.tv.liveAccess.collection.waitingText", { count })}
          </p>
          <ul className="divide-border/60 overlay-scroll max-h-96 divide-y overflow-y-auto rounded-lg border">
            {waiting.map((channel) => (
              <li key={channel.id} className="flex flex-wrap items-center gap-2 px-3 py-1.5">
                <span className="min-w-32 flex-1 text-sm wrap-anywhere">
                  <bdi>{channel.name}</bdi>
                </span>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={held}
                  aria-label={t("web.admin.tv.liveAccess.collection.allowNamed", {
                    channel: channel.name,
                  })}
                  onClick={() => void allow([channel.id])}
                >
                  {t("web.admin.tv.liveAccess.collection.allow")}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={off}
                  aria-label={t("web.admin.tv.liveAccess.collection.leaveOutNamed", {
                    channel: channel.name,
                  })}
                  onClick={() => onLeaveOut(channel.id)}
                >
                  {t("web.admin.tv.liveAccess.collection.leaveOut")}
                </Button>
              </li>
            ))}
          </ul>
          {edited ? (
            <p role="status" className="text-sm">
              {t("web.admin.tv.liveAccess.collection.saveFirst")}
            </p>
          ) : unnamed > 0 ? (
            <p className="text-sm">
              {t("web.admin.tv.liveAccess.collection.moreWaiting", {
                count_text: numberText(unnamed),
              })}
            </p>
          ) : null}
          <p className="text-muted-foreground text-xs">
            {t("web.admin.tv.liveAccess.collection.waitingHint")}
          </p>
        </>
      ) : null}
      {error ? (
        <p role="alert" className="text-destructive text-sm">
          {error}
        </p>
      ) : null}
    </section>
  );
}
