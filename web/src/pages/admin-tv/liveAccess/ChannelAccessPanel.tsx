import { useState } from "react";

import type { AdminTvChannel, AdminTvCollection } from "@/api/v2/adminTv";
import type { LiveAccessPerson } from "@/api/v2/adminTvLiveAccess";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveAccessPeople } from "@/hooks/queries/admin/liveAccess";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { SubjectLink } from "./SubjectLink";
import { useTargetNames } from "./targetText";

/** How many are named before “and 5 more”. */
const NAMED = 3;

/** Who can watch a channel, in a line, and where it comes from. */
export function ChannelAccessPanel({
  channel,
  collections,
}: {
  channel: AdminTvChannel;
  collections?: readonly AdminTvCollection[];
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const has = useLiveAccessPeople(channel.id, "has");
  const first = has.data?.pages[0];
  const shown = first?.items.slice(0, NAMED) ?? [];
  const source = channel.live?.source.name ?? t("web.admin.tv.liveAccess.names.virtual");
  const held = (collections ?? [])
    .filter((collection) => channel.collection_ids.includes(collection.id))
    .map((collection) => collection.name);
  return (
    <section className={cn("surface-panel space-y-3 rounded-2xl p-4 sm:p-5", TOUCH_TARGETS)}>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-base font-semibold">{t("web.admin.tv.liveAccess.who.title")}</h2>
        <Button type="button" variant="outline" size="sm" onClick={() => setOpen(true)}>
          {t("web.admin.tv.liveAccess.who.everyone")}
        </Button>
      </div>
      {has.isError && !first ? (
        <p role="alert" className="text-sm">
          {t("web.admin.tv.liveAccess.sees.failed")}
        </p>
      ) : !first ? (
        <Skeleton className="h-5 w-48" />
      ) : !channel.enabled ? (
        <p className="text-sm">{t("web.admin.tv.liveAccess.sees.off")}</p>
      ) : first.has === 0 ? (
        <p className="text-sm">{t("web.admin.tv.liveAccess.who.empty")}</p>
      ) : (
        <p className="flex flex-wrap gap-x-2 gap-y-1 text-sm">
          {shown.map((person) => (
            <PersonLink key={`${person.user_id}/${person.profile_id}`} person={person} />
          ))}
          {first.has > shown.length ? (
            <span className="text-muted-foreground">
              {t("web.admin.tv.liveAccess.who.more", {
                count_text: numberText(first.has - shown.length),
              })}
            </span>
          ) : null}
        </p>
      )}
      <p className="text-muted-foreground text-xs wrap-anywhere">
        {held.length > 0
          ? t("web.admin.tv.liveAccess.who.from", {
              source,
              count: held.length,
              names: joinList(held),
            })
          : t("web.admin.tv.liveAccess.who.fromAlone", { source })}
      </p>
      {open ? (
        <Dialog open onOpenChange={setOpen}>
          <DialogContent className={cn("sm:max-w-xl", TOUCH_TARGETS)} aria-describedby={undefined}>
            <DialogHeader>
              <DialogTitle>
                {t("web.admin.tv.liveAccess.who.accessTo", { channel: channel.name })}
              </DialogTitle>
            </DialogHeader>
            <People channelId={channel.id} access="has" />
            <People channelId={channel.id} access="none" />
          </DialogContent>
        </Dialog>
      ) : null}
    </section>
  );
}

/** A profile with a limit has access of its own; any other opens its user's. */
function PersonLink({ person }: { person: LiveAccessPerson }) {
  const t = useT();
  return (
    <SubjectLink
      subject={{
        kind: person.limited ? "profile" : "user",
        user_id: person.user_id,
        profile_id: person.profile_id,
        name: t("web.admin.tv.liveAccess.review.profileOf", {
          profile: person.profile_name,
          user: person.user_name,
        }),
      }}
    />
  );
}

function People({ channelId, access }: { channelId: string; access: "has" | "none" }) {
  const t = useT();
  const read = useLiveAccessPeople(channelId, access);
  const first = read.data?.pages[0];
  const { nameOf } = useTargetNames();
  const reason = (person: LiveAccessPerson): string => {
    switch (person.reason) {
      case "off":
      case "empty":
        return t("web.admin.tv.liveAccess.sees.off");
      case "group":
        return t("web.admin.tv.liveAccess.sees.groupNoAccess", { group: person.group_name ?? "" });
      case "account":
        return t("web.admin.tv.liveAccess.editor.userNoAccess", { user: person.user_name });
      case "rating":
        return t("web.admin.tv.liveAccess.who.rating");
      case "waiting":
        return t("web.admin.tv.liveAccess.sees.waiting");
      case "not_added":
        return "";
      case undefined:
        break;
    }
    if (person.automatic) return t("web.admin.tv.liveAccess.who.automatic");
    const via = person.via.find((target) => target.kind !== "channel");
    if (via) return t("web.admin.tv.liveAccess.sees.through", { name: nameOf(via) });
    return person.all && !person.limited ? t("web.admin.tv.liveAccess.sees.all") : "";
  };
  if (read.isError && !first)
    return (
      <p role="alert" className="text-sm">
        {t("web.admin.tv.liveAccess.sees.failed")}
      </p>
    );
  if (!first) return <Skeleton className="h-16 w-full" />;
  const total = access === "has" ? first.has : first.none;
  if (total === 0) return null;
  return (
    <section className="space-y-2">
      <h3 className="text-sm font-semibold">
        {t(
          access === "has"
            ? "web.admin.tv.liveAccess.sees.has"
            : "web.admin.tv.liveAccess.sees.hasNot",
          { count_text: numberText(total) },
        )}
      </h3>
      <ul className="divide-border/60 divide-y rounded-lg border">
        {read.data?.pages
          .flatMap((page) => page.items)
          .map((person) => (
            <li
              key={`${person.user_id}/${person.profile_id}`}
              className="flex items-center gap-3 px-3 py-2 text-sm"
            >
              <span className="min-w-0 flex-1 wrap-anywhere">
                <PersonLink person={person} />
              </span>
              <span className="text-muted-foreground max-w-[50%] text-end text-xs wrap-anywhere">
                {reason(person)}
              </span>
            </li>
          ))}
      </ul>
      {read.hasNextPage ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={read.isFetchingNextPage}
          onClick={() => void read.fetchNextPage()}
        >
          {t("web.admin.tv.liveAccess.sees.more")}
        </Button>
      ) : null}
    </section>
  );
}
