import { useRef, useState } from "react";

import type { LiveAccessSetting } from "@/api/v2/adminTvLiveAccess";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveAccessSetting } from "@/hooks/queries/admin/liveAccess";
import { numberText, useT } from "@/i18n";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { AccessForDialog } from "./AccessForDialog";
import { LiveAccessEditor } from "./LiveAccessEditor";
import { useTargetNames } from "./targetText";

/** What a setting holds, in a line: “All virtual channels, Sports in Playlist A”. */
function useSettingText() {
  const t = useT();
  const { shortList } = useTargetNames();
  return (setting: LiveAccessSetting): string =>
    setting.mode === "all"
      ? t("web.admin.tv.liveAccess.mode.all")
      : setting.mode === "chosen" && setting.targets.length > 0
        ? shortList(setting.targets)
        : t("web.admin.tv.liveAccess.mode.none");
}

const reachesStreams = (setting: Pick<LiveAccessSetting, "mode" | "targets">) =>
  setting.mode === "all" ||
  (setting.mode === "chosen" && setting.targets.some((target) => target.kind !== "virtual"));

/** What a new access group starts with. */
const onlyVirtual = ({ mode, targets }: Pick<LiveAccessSetting, "mode" | "targets">) =>
  mode === "chosen" && targets.length === 1 && targets[0]?.kind === "virtual";

/** The live channels of an access group or a user: what is set, how many channels that is, and Edit. */
export function LiveAccessCard({
  subject,
  name,
  noLiveStreams = false,
  mainProfile,
}: {
  subject: { kind: "group"; groupId: string } | { kind: "user"; userId: string };
  name: string;
  /** No live stream may be started here: channels show and don't play. */
  noLiveStreams?: boolean;
  /** The user's main profile, whose channels “Access for” lists. */
  mainProfile?: { id: string; name: string; limited: boolean; contentRating?: string };
}) {
  const t = useT();
  const text = useSettingText();
  const read = useLiveAccessSetting(subject);
  const [open, setOpen] = useState<"editor" | "list" | null>(null);
  const edit = useRef<HTMLButtonElement>(null);
  const list = useRef<HTMLButtonElement>(null);
  const setting = read.data;
  const group = setting?.value.group;
  const follows = setting?.value.mode === "group";
  const effective = follows ? group : setting?.value;

  const summary = (): string => {
    if (!setting) return "";
    if (subject.kind === "group") return text(setting.value);
    if (!follows) return t("web.admin.tv.liveAccess.card.own", { channels: text(setting.value) });
    return group
      ? t("web.admin.tv.liveAccess.card.sameAs", { name: group.name })
      : t("web.admin.tv.liveAccess.card.noGroup", { name });
  };

  return (
    <DetailCard
      title={t("web.tv.title")}
      description={
        subject.kind === "group"
          ? t("web.admin.tv.liveAccess.card.group")
          : group && setting && !follows
            ? t("web.admin.tv.liveAccess.card.replaces", { group: group.name })
            : undefined
      }
    >
      <div className="space-y-2 px-4 py-3.5 text-sm sm:px-5">
        {read.isError ? (
          <p role="alert">{t("web.admin.tv.liveAccess.card.loadFailed")}</p>
        ) : !setting ? (
          <Skeleton className="h-8 w-full" />
        ) : (
          <>
            <div className="flex items-center gap-3">
              <p className="min-w-0 flex-1 wrap-anywhere">
                {[
                  summary(),
                  t("web.admin.tv.liveAccess.count.channels", {
                    count: setting.value.channels,
                    count_text: numberText(setting.value.channels),
                  }),
                ].join(" · ")}
              </p>
              <Button
                ref={edit}
                type="button"
                variant="outline"
                size="sm"
                aria-label={t("web.admin.tv.liveAccess.card.editFor", { name })}
                onClick={() => setOpen("editor")}
              >
                {t("web.admin.tv.liveAccess.card.edit")}
              </Button>
            </div>
            {subject.kind === "group" && onlyVirtual(setting.value) ? (
              <p role="note" className="text-muted-foreground">
                {t("web.admin.tv.liveAccess.card.startsVirtual")}
              </p>
            ) : null}
            {noLiveStreams && effective && reachesStreams(effective) ? (
              <p role="note" className="text-muted-foreground">
                {subject.kind === "group"
                  ? t("web.admin.tv.liveAccess.card.noStreamsGroup")
                  : t("web.admin.tv.liveAccess.card.noStreamsUser", { name })}
              </p>
            ) : null}
            {subject.kind === "user" && mainProfile ? (
              <Button
                ref={list}
                type="button"
                variant="link"
                className="text-foreground h-auto p-0 underline"
                onClick={() => setOpen("list")}
              >
                {t("web.admin.tv.liveAccess.card.accessFor", { name })}
              </Button>
            ) : null}
          </>
        )}
      </div>
      {open === "editor" && setting ? (
        <LiveAccessEditor
          subject={subject}
          name={name}
          setting={setting}
          onClose={() => setOpen(null)}
          onCloseAutoFocus={(event) => {
            event.preventDefault();
            edit.current?.focus();
          }}
        />
      ) : null}
      {open === "list" && subject.kind === "user" && mainProfile ? (
        <AccessForDialog
          profile={mainProfile}
          user={{ id: subject.userId, name }}
          group={follows ? group?.name : undefined}
          onClose={() => setOpen(null)}
          onCloseAutoFocus={(event) => {
            event.preventDefault();
            list.current?.focus();
          }}
        />
      ) : null}
    </DetailCard>
  );
}
