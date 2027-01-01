import { useId } from "react";
import { Link } from "react-router";
import { toast } from "sonner";

import type { LiveAccessSubject, LiveAccessUpgradeProfile } from "@/api/v2/adminTvLiveAccess";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  useDismissLiveAccessUpgrade,
  useLiveAccessUpgrade,
} from "@/hooks/queries/admin/liveAccess";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { counted } from "@/pages/admin-tv/live/liveText";

import { SubjectLink, useSubjectKind } from "./SubjectLink";

/** How many channels of a list are named. */
const NAMED = 5;

/** What the upgrade to this way of setting access changed for whom, until an administrator puts it away. */
export function UpgradeNotice() {
  const t = useT();
  const headingId = useId();
  const upgrade = useLiveAccessUpgrade().data;
  const dismiss = useDismissLiveAccessUpgrade();
  if (!upgrade) return null;
  const more = upgrade.profile_count - upgrade.profiles.length;
  return (
    <section
      aria-labelledby={headingId}
      className="surface-panel space-y-3 rounded-2xl p-4 text-sm sm:p-5"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 id={headingId} className="text-base font-semibold">
          {t("web.admin.tv.liveAccess.update.title")}
        </h2>
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={dismiss.isPending}
          onClick={() =>
            dismiss.mutate(undefined, {
              onError: (error) =>
                toast.error(readableErrorText(error, t("web.admin.tv.common.actionFailed"))),
            })
          }
        >
          {t("web.admin.tv.liveAccess.update.dismiss")}
        </Button>
      </div>
      {upgrade.collections.length > 0 ? (
        <p className="flex flex-wrap gap-x-2">
          {t("web.admin.tv.liveAccess.update.collections")}
          {upgrade.collections.map(({ id, name }) => (
            <Link
              key={id}
              to={`/admin/live/collections/${encodeURIComponent(id)}`}
              className="underline underline-offset-2"
            >
              <bdi>{name}</bdi>
            </Link>
          ))}
        </p>
      ) : null}
      {upgrade.no_live_streams_count > 0 ? (
        <p>
          {t("web.admin.tv.liveAccess.update.noStreams", counted(upgrade.no_live_streams_count))}
        </p>
      ) : null}
      {upgrade.profiles.length > 0 ? (
        <ul
          aria-labelledby={headingId}
          // A list cut off by its height is reached by keyboard too.
          tabIndex={0}
          className="divide-border/50 max-h-96 divide-y overflow-y-auto"
        >
          {upgrade.profiles.map((profile) => (
            <ProfileChange key={`${profile.user_id}/${profile.profile_id}`} profile={profile} />
          ))}
          {more > 0 ? (
            <li className="text-muted-foreground py-2.5">
              {t("web.admin.tv.liveAccess.update.more", counted(more))}
            </li>
          ) : null}
        </ul>
      ) : null}
    </section>
  );
}

function ProfileChange({ profile }: { profile: LiveAccessUpgradeProfile }) {
  const t = useT();
  const kindOf = useSubjectKind();
  const subject: LiveAccessSubject = {
    kind: "profile",
    user_id: profile.user_id,
    profile_id: profile.profile_id,
    name: profile.profile_name,
    user_name: profile.user_name,
  };
  const names = (channels: LiveAccessUpgradeProfile["removed"], count: number) => {
    const first = joinList(channels.slice(0, NAMED).map(({ name }) => name));
    const rest = count - Math.min(channels.length, NAMED);
    return first === "" || rest <= 0
      ? first
      : t("web.admin.tv.liveAccess.names.more", { names: first, count_text: numberText(rest) });
  };
  return (
    <li className="space-y-1 py-2.5 wrap-anywhere">
      <p className="flex flex-wrap gap-x-1.5">
        <SubjectLink subject={subject} className="font-semibold" />
        <span className="text-muted-foreground">{kindOf(subject)}</span>
      </p>
      {profile.removed_count > 0 ? (
        <p className="flex flex-wrap gap-x-1.5">
          <span className="text-destructive">
            {t("web.admin.tv.liveAccess.update.removed", counted(profile.removed_count))}
          </span>
          <span className="text-muted-foreground">
            {names(profile.removed, profile.removed_count)}
          </span>
        </p>
      ) : null}
      {profile.content_rating ? (
        <p>{t("web.admin.tv.liveAccess.update.childLimit", { rating: profile.content_rating })}</p>
      ) : profile.removed_count > 0 ? (
        <p>
          {t("web.admin.tv.liveAccess.update.restore", {
            user: profile.user_name,
            link: (chunks) => (
              <Link
                to={`/admin/users/${encodeURIComponent(profile.user_id)}?tab=access`}
                className="underline underline-offset-2"
              >
                {chunks}
              </Link>
            ),
          })}
        </p>
      ) : null}
      {profile.automatic_count > 0 ? (
        <p className="flex flex-wrap gap-x-1.5">
          {t("web.admin.tv.liveAccess.update.automatic", counted(profile.automatic_count))}
          <span className="text-muted-foreground">
            {names(profile.automatic, profile.automatic_count)}
          </span>
        </p>
      ) : null}
    </li>
  );
}
