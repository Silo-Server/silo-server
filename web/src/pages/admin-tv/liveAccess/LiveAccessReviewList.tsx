import type { ReactNode } from "react";

import type { LiveAccessReview } from "@/api/v2/liveAccessReview";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";

import { useTargetNames } from "./targetText";

type ProfileChange = LiveAccessReview["profiles"][number];
type ChannelList = ProfileChange["added"];

const UNRATED = [
  ["unrated_opened", "web.admin.tv.liveAccess.review.unratedOpened"],
  ["unrated_closed", "web.admin.tv.liveAccess.review.unratedClosed"],
  ["unrated_granted", "web.admin.tv.liveAccess.review.unratedGranted"],
  ["unrated_ungranted", "web.admin.tv.liveAccess.review.unratedUngranted"],
] as const;

/** Whether anything of a person's part is about now, not about channels that are off. */
function changesNow(person: ProfileChange): boolean {
  return (
    person.added.count > 0 ||
    person.removed.count > 0 ||
    person.waiting.count > 0 ||
    person.unrated_opened.count > 0 ||
    person.unrated_closed.count > 0 ||
    person.unrated_granted.count > 0 ||
    person.unrated_ungranted.count > 0 ||
    person.limits_after !== undefined
  );
}

/**
 * Who gains and loses which channels, as an administrator reads it before
 * saving. People who only keep a channel another way are named when nobody
 * gains or loses anything.
 */
export function LiveAccessReviewList({
  review,
  detached,
}: {
  review: LiveAccessReview;
  /** A user who stops following an access group with this save. */
  detached?: { user: string; group: string };
}) {
  const t = useT();
  const { nameOf } = useTargetNames();
  const channels = new Map(review.channels.map((channel) => [channel.id, channel.name]));
  const names = (list: Pick<ChannelList, "count" | "channel_ids">): string => {
    const shown = joinList(list.channel_ids.map((id) => channels.get(id) ?? id));
    const rest = list.count - list.channel_ids.length;
    return rest > 0
      ? t("web.admin.tv.liveAccess.review.more", { names: shown, count_text: numberText(rest) })
      : shown;
  };
  const counted = (list: ChannelList) => ({
    count: list.count,
    count_text: numberText(list.count),
  });
  const now = review.profiles.filter(changesNow);
  const people = now.length > 0 ? now : review.profiles.filter((person) => person.stay_count > 0);
  const later = review.profiles.filter(
    (person) => person.added_later.count + person.removed_later.count > 0,
  );
  const leftOut = review.profile_count - review.profiles.length;

  const gains = (list: ChannelList) =>
    list.count > 0 ? (
      <div>
        <p className="font-medium text-emerald-500">
          {t("web.admin.tv.liveAccess.review.added", counted(list))}
        </p>
        <p className="text-muted-foreground text-xs wrap-anywhere">{names(list)}</p>
      </div>
    ) : null;
  const losses = (list: ChannelList, all: boolean) =>
    list.count > 0 ? (
      <div>
        <p className="text-destructive font-medium">
          {t(
            all
              ? "web.admin.tv.liveAccess.review.removedAll"
              : "web.admin.tv.liveAccess.review.removed",
            counted(list),
          )}
        </p>
        <p className="text-muted-foreground text-xs wrap-anywhere">{names(list)}</p>
      </div>
    ) : null;

  return (
    <div className="divide-border/60 divide-y text-sm [&>*]:py-3 [&>*:first-child]:pt-0 [&>*:last-child]:pb-0">
      {review.allowed.map((entry) => (
        <section key={entry.collection_id} className="space-y-1">
          <h4 className="font-medium wrap-anywhere">
            {t("web.admin.tv.liveAccess.review.allowIn", { collection: entry.collection_name })}
          </h4>
          <p className="wrap-anywhere">{names(entry)}</p>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.tv.liveAccess.review.allowLater")}
          </p>
        </section>
      ))}
      {detached ? <p>{t("web.admin.tv.liveAccess.review.detached", detached)}</p> : null}
      {people.map((person) => (
        <Person key={`${person.user_id}/${person.profile_id}`} person={person}>
          {gains(person.added)}
          {losses(person.removed, person.after === 0)}
          <StaysNotes person={person} names={names} nameOf={nameOf} />
          {person.waiting.count > 0 ? (
            <Note>
              {t("web.admin.tv.liveAccess.review.waits", {
                count: person.waiting.count,
                channels: names(person.waiting),
              })}
            </Note>
          ) : null}
          {person.limits_after ? <Note>{t("web.admin.tv.liveAccess.review.limits")}</Note> : null}
          {UNRATED.map(([change, text]) =>
            person[change].count > 0 ? (
              <Note key={change}>{t(text, { channels: names(person[change]) })}</Note>
            ) : null,
          )}
        </Person>
      ))}
      {people.length === 0 ? <p>{t("web.admin.tv.liveAccess.review.nothing")}</p> : null}
      {later.length > 0 ? (
        <section className="space-y-2">
          <h4 className="font-medium">{t("web.admin.tv.liveAccess.review.laterTitle")}</h4>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.tv.liveAccess.review.laterText")}
          </p>
          {later.map((person) => (
            <Person key={`${person.user_id}/${person.profile_id}`} person={person}>
              {gains(person.added_later)}
              {losses(person.removed_later, false)}
            </Person>
          ))}
        </section>
      ) : null}
      {leftOut > 0 ? (
        <p>
          {t("web.admin.tv.liveAccess.review.morePeople", {
            count: leftOut,
            count_text: numberText(leftOut),
          })}
        </p>
      ) : null}
    </div>
  );
}

function Note({ children }: { children: ReactNode }) {
  return <p className="text-muted-foreground text-xs wrap-anywhere">{children}</p>;
}

function Person({ person, children }: { person: ProfileChange; children: ReactNode }) {
  const t = useT();
  return (
    <section className="space-y-1.5">
      <h4 className="font-semibold wrap-anywhere">
        {t("web.admin.tv.liveAccess.review.profileOf", {
          profile: person.profile_name,
          user: person.user_name,
        })}
      </h4>
      {children}
    </section>
  );
}

/** The channels that stay, by what still gives them. */
function StaysNotes({
  person,
  names,
  nameOf,
}: {
  person: ProfileChange;
  names: (list: Pick<ChannelList, "count" | "channel_ids">) => string;
  nameOf: ReturnType<typeof useTargetNames>["nameOf"];
}) {
  const t = useT();
  const automatic: string[] = [];
  const added: string[] = [];
  const through = new Map<string, string[]>();
  for (const stay of person.stays) {
    if (stay.automatic) automatic.push(stay.channel_id);
    for (const target of stay.via) {
      if (target.kind === "channel") {
        added.push(stay.channel_id);
        continue;
      }
      const name = nameOf(target);
      through.set(name, [...(through.get(name) ?? []), stay.channel_id]);
    }
  }
  const list = (ids: string[]) => names({ count: ids.length, channel_ids: ids });
  return (
    <>
      {automatic.length > 0 ? (
        <Note>
          {t("web.admin.tv.liveAccess.review.stillAutomatic", { channels: list(automatic) })}
        </Note>
      ) : null}
      {added.length > 0 ? (
        <Note>{t("web.admin.tv.liveAccess.review.stillAdded", { channels: list(added) })}</Note>
      ) : null}
      {[...through].map(([name, ids]) => (
        <Note key={name}>
          {t("web.admin.tv.liveAccess.review.stillThrough", { name, channels: list(ids) })}
        </Note>
      ))}
    </>
  );
}
