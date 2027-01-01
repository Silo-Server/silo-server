import { useEffect, useRef, useState } from "react";
import { useLocation } from "react-router";

import type { LiveAccessProfileSummary } from "@/api/v2/adminTvLiveAccess";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveAccessSetting } from "@/hooks/queries/admin/liveAccess";
import { numberText, useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { AccessForDialog } from "./AccessForDialog";
import { LiveAccessEditor } from "./LiveAccessEditor";

/** “4 automatic · 1 added · 5 channels”, or “Same as cousin · 13 channels”. */
export function useProfileChannelsText() {
  const t = useT();
  return (summary: LiveAccessProfileSummary, user: string): string => {
    const count = (n: number) => ({ count_text: numberText(n) });
    const added = summary.channels - summary.automatic;
    const parts = summary.limited
      ? [
          t("web.admin.tv.liveAccess.profiles.automatic", count(summary.automatic)),
          ...(added > 0 ? [t("web.admin.tv.liveAccess.profiles.added", count(added))] : []),
          ...(summary.waiting > 0
            ? [t("web.admin.tv.liveAccess.editor.waiting", count(summary.waiting))]
            : []),
        ]
      : [t("web.admin.tv.liveAccess.card.sameAs", { name: user })];
    return [
      ...parts,
      t("web.admin.tv.liveAccess.count.channels", {
        count: summary.channels,
        ...count(summary.channels),
      }),
    ].join(" · ");
  };
}

/** A profile's live channels on its row, with the list of them. */
export function ProfileLiveLine({
  summary,
  name,
  user,
}: {
  summary: LiveAccessProfileSummary;
  name: string;
  user: { id: string; name: string };
}) {
  const t = useT();
  const text = useProfileChannelsText();
  const [open, setOpen] = useState(false);
  // Opened from a name on a Live page: this profile's line among the others.
  const named = new URLSearchParams(useLocation().search).get("profile") === summary.profile_id;
  const list = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!named) return;
    list.current?.scrollIntoView({ block: "center" });
    list.current?.focus({ preventScroll: true });
  }, [named]);
  return (
    <div className="text-muted-foreground flex flex-wrap items-baseline gap-x-2 text-xs">
      <span>{t("web.admin.tv.liveAccess.profiles.label")}</span>
      <span className="text-foreground">{text(summary, user.name)}</span>
      <Button
        ref={list}
        type="button"
        variant="link"
        className="text-foreground h-auto p-0 text-xs underline"
        onClick={() => setOpen(true)}
      >
        {t("web.admin.tv.liveAccess.card.accessFor", { name })}
      </Button>
      {open ? (
        <AccessForDialog
          profile={{
            id: summary.profile_id,
            name,
            limited: summary.limited,
            contentRating: summary.content_rating,
          }}
          user={user}
          onClose={() => setOpen(false)}
        />
      ) : null}
    </div>
  );
}

/** Opens the editor of a kids or limited profile. */
export function EditProfileChannels({
  profileId,
  name,
  user,
  variant = "outline",
}: {
  profileId: string;
  name: string;
  user: { id: string; name: string };
  variant?: "outline" | "link";
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const subject = { kind: "profile", userId: user.id, profileId } as const;
  const read = useLiveAccessSetting(subject, open);
  const edit = useRef<HTMLButtonElement>(null);
  const dismissed = useRef(false);
  return (
    <>
      <Button
        ref={edit}
        type="button"
        variant={variant}
        size="sm"
        className={variant === "link" ? "text-foreground h-auto p-0 underline" : undefined}
        aria-label={t("web.admin.tv.liveAccess.card.editFor", { name })}
        onClick={() => {
          dismissed.current = false;
          setOpen(true);
        }}
      >
        {t("web.admin.tv.liveAccess.card.editChannels")}
      </Button>
      {open && !read.data ? (
        <Dialog
          open
          onOpenChange={(next) => {
            if (next) return;
            dismissed.current = true;
            setOpen(false);
          }}
        >
          <DialogContent
            className={cn("sm:max-w-xl", TOUCH_TARGETS)}
            aria-describedby={undefined}
            onCloseAutoFocus={(event) => {
              // The editor that takes its place has the focus by then.
              event.preventDefault();
              if (dismissed.current) edit.current?.focus();
            }}
          >
            <DialogHeader>
              <DialogTitle>{t("web.admin.tv.liveAccess.editor.title", { name })}</DialogTitle>
            </DialogHeader>
            {read.isError && !read.isFetching ? (
              <>
                <p role="alert" className="text-sm">
                  {t("web.admin.tv.liveAccess.card.loadFailed")}
                </p>
                <DialogFooter>
                  <Button type="button" onClick={() => void read.refetch()}>
                    {t("common.tryAgain")}
                  </Button>
                </DialogFooter>
              </>
            ) : (
              <Skeleton className="h-40 w-full" />
            )}
          </DialogContent>
        </Dialog>
      ) : null}
      {open && read.data ? (
        <LiveAccessEditor
          subject={subject}
          name={name}
          user={user.name}
          setting={read.data}
          onClose={() => setOpen(false)}
          onCloseAutoFocus={(event) => {
            event.preventDefault();
            edit.current?.focus();
          }}
        />
      ) : null}
    </>
  );
}
