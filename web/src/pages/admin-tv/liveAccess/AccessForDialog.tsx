import { useState } from "react";

import type { LiveAccessProfileChannel } from "@/api/v2/adminTvLiveAccess";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { useLiveAccessProfileChannels } from "@/hooks/queries/admin/liveAccess";
import { useDebounce } from "@/hooks/useDebounce";
import { numberText, useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { useTargetNames } from "./targetText";

const SEARCH_DEBOUNCE_MS = 250;

/** Every channel for one profile: whether it can watch it, and through what or why not. */
export function AccessForDialog({
  profile,
  user,
  group,
  onClose,
  onCloseAutoFocus,
}: {
  profile: { id: string; name: string; limited: boolean; contentRating?: string };
  user: { id: string; name: string };
  /** The access group whose channels the user has; absent with a setting of their own. */
  group?: string;
  onClose: () => void;
  onCloseAutoFocus?: (event: Event) => void;
}) {
  const t = useT();
  const { nameOf } = useTargetNames();
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const read = useLiveAccessProfileChannels(
    { userId: user.id, profileId: profile.id },
    wanted,
    true,
  );
  const rows = read.data?.pages.flatMap((page) => page.items) ?? [];

  // The whole list says how many the profile has; anything else counts what is
  // shown, with a plus while there is more.
  const loaded = (count: number) => numberText(count) + (read.hasNextPage ? "+" : "");
  const total = wanted ? undefined : read.data?.pages[0]?.channels;

  // Empty when there is nothing to add: the heading already says access or none.
  const reason = (row: LiveAccessProfileChannel): string => {
    switch (row.reason) {
      case "off":
        return t("web.admin.tv.liveAccess.sees.off");
      case "group":
        return group ? t("web.admin.tv.liveAccess.sees.groupNoAccess", { group }) : "";
      case "account":
        return profile.limited
          ? t("web.admin.tv.liveAccess.editor.userNoAccess", { user: user.name })
          : "";
      case "rating":
        return profile.contentRating
          ? t("web.admin.tv.liveAccess.editor.ratingAbove", { rating: profile.contentRating })
          : "";
      case "waiting":
        return t("web.admin.tv.liveAccess.sees.waiting");
      case undefined:
        break;
      default:
        return "";
    }
    if (row.automatic && profile.contentRating)
      return t("web.admin.tv.liveAccess.editor.automaticWithin", { rating: profile.contentRating });
    const via = row.via.find((target) => target.kind !== "channel");
    if (via) return t("web.admin.tv.liveAccess.sees.through", { name: nameOf(via) });
    return !profile.limited && row.via.length === 0 ? t("web.admin.tv.liveAccess.sees.all") : "";
  };
  const section = (access: boolean) => {
    const shown = rows.filter((row) => row.access === access);
    if (shown.length === 0) return null;
    return (
      <section className="space-y-2">
        <h3 className="text-sm font-semibold">
          {t(access ? "web.admin.tv.liveAccess.sees.has" : "web.admin.tv.liveAccess.sees.hasNot", {
            count_text: access && total !== undefined ? numberText(total) : loaded(shown.length),
          })}
        </h3>
        <ul className="divide-border/60 divide-y rounded-lg border">
          {shown.map((row) => (
            <li key={row.id} className="flex items-center gap-3 px-3 py-2 text-sm">
              <span className="min-w-0 flex-1 wrap-anywhere">
                <bdi>{row.name}</bdi>
              </span>
              <span className="text-muted-foreground max-w-[50%] text-end text-xs wrap-anywhere">
                {reason(row)}
              </span>
            </li>
          ))}
        </ul>
      </section>
    );
  };

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        className={cn("sm:max-w-xl", TOUCH_TARGETS)}
        aria-describedby={undefined}
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <DialogHeader>
          <DialogTitle>
            {t("web.admin.tv.liveAccess.card.accessFor", { name: profile.name })}
          </DialogTitle>
        </DialogHeader>
        {group ? (
          <p className="text-muted-foreground text-sm">
            {t("web.admin.tv.liveAccess.sees.sameAs", { user: user.name, group })}
          </p>
        ) : null}
        <Input
          type="search"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          placeholder={t("web.admin.tv.liveAccess.editor.findChannel")}
          aria-label={t("web.admin.tv.liveAccess.editor.findChannel")}
        />
        {read.isError ? (
          <p role="alert" className="text-sm">
            {t("web.admin.tv.liveAccess.sees.failed")}
          </p>
        ) : null}
        {section(true)}
        {section(false)}
        {read.isSuccess && rows.length === 0 ? (
          <p role="status" className="text-muted-foreground text-sm">
            {t("web.admin.tv.liveAccess.editor.nothingFound")}
          </p>
        ) : null}
        {read.hasNextPage ? (
          <Button
            type="button"
            variant="outline"
            disabled={read.isFetchingNextPage}
            onClick={() => void read.fetchNextPage()}
          >
            {t("web.admin.tv.liveAccess.sees.more")}
          </Button>
        ) : null}
      </DialogContent>
    </Dialog>
  );
}
