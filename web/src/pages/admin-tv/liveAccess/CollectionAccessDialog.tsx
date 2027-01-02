import { useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import type { AccessSubjectRef } from "@/api/v2/adminTvLiveAccess";
import {
  draftLiveAccess,
  getLiveAccessSetting,
  liveAccessTarget,
  liveAccessTargetKey,
  previewLiveAccessSetting,
  reviewOfError,
  saveLiveAccessSetting,
  type LiveAccessSettingBody,
  type LiveAccessSubjectRow,
  type LiveAccessTarget,
} from "@/api/v2/adminTvLiveAccess";
import type { LiveAccessReview } from "@/api/v2/liveAccessReview";
import { readableErrorText, V2ProblemError } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveAccessSubjects, useRefreshLiveAccess } from "@/hooks/queries/admin/liveAccess";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { useSingleFlight } from "../useGuardedEditor";
import { CollectionNote } from "./CollectionNote";
import { LiveAccessReviewList } from "./LiveAccessReviewList";
import { SubjectLink, useSubjectKind } from "./SubjectLink";

const SEARCH_DEBOUNCE_MS = 250;
const SEP = " · ";

const refOf = (row: LiveAccessSubjectRow): AccessSubjectRef =>
  row.kind === "group"
    ? { kind: "group", groupId: row.group_id ?? "" }
    : row.kind === "user"
      ? { kind: "user", userId: row.user_id ?? "" }
      : { kind: "profile", userId: row.user_id ?? "", profileId: row.profile_id ?? "" };

const keyOf = (row: LiveAccessSubjectRow) => JSON.stringify(refOf(row));

/** What is set for a subject now, with the group a user follows. */
async function readNow(row: LiveAccessSubjectRow) {
  const setting = await getLiveAccessSetting(refOf(row));
  const group = setting.value.mode === "group" ? setting.value.group : undefined;
  const draft =
    row.kind === "profile"
      ? await draftLiveAccess(
          {
            mode: "chosen",
            targets: setting.value.targets.map(liveAccessTarget),
            user_id: row.user_id,
            profile_id: row.profile_id,
          },
          setting.profileContext,
        )
      : undefined;
  return { setting, group, draft };
}

type Now = Awaited<ReturnType<typeof readNow>>;

interface Change {
  /** Why nothing is saved: they have every channel, or have it from their group. */
  reason?: "all" | "group";
  unchanged: string[];
  body: LiveAccessSettingBody | null;
}

/** What adding or removing collections would save, and what it leaves as it is. */
function changeOf(now: Now, ids: readonly string[], add: boolean): Change {
  const { setting, group } = now;
  // A user without a group has nothing to copy.
  const from = group ?? setting.value;
  const held = new Set(from.targets.map(liveAccessTargetKey));
  const targetOf = (id: string): LiveAccessTarget => ({ kind: "collection", collection_id: id });
  const holds = (id: string) => held.has(liveAccessTargetKey(targetOf(id)));
  const unchanged = ids.filter((id) => holds(id) === add);
  const changed = ids.filter((id) => holds(id) !== add);
  if (from.mode === "all") return { reason: "all", unchanged: [], body: null };
  if (group && !add)
    return {
      reason: changed.length > 0 ? "group" : undefined,
      unchanged: changed.length > 0 ? [] : unchanged,
      body: null,
    };
  const gone = new Set(changed.map((id) => liveAccessTargetKey(targetOf(id))));
  const body: LiveAccessSettingBody | null =
    changed.length === 0
      ? null
      : {
          mode: "chosen",
          targets: add
            ? [...from.targets.map(liveAccessTarget), ...changed.map(targetOf)]
            : from.targets
                .filter((target) => !gone.has(liveAccessTargetKey(target)))
                .map(liveAccessTarget),
        };
  return { reason: undefined, unchanged, body };
}

/**
 * Adds or removes access to one collection or several, for one group, user or
 * limited profile: the same setting as on that one's own page, with the same
 * review before it is saved.
 */
export function CollectionAccessDialog({
  collections,
  add,
  onClose,
  onSaved,
}: {
  collections: readonly AdminTvCollection[];
  add: boolean;
  onClose: () => void;
  onSaved: () => void;
}) {
  const t = useT();
  const title = t(
    add ? "web.admin.tv.liveAccess.shortcut.add" : "web.admin.tv.liveAccess.shortcut.remove",
  );
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const subjects = useLiveAccessSubjects({ search: wanted });
  const kindOf = useSubjectKind();
  const [picked, setPicked] = useState<LiveAccessSubjectRow | null>(null);
  const now = useQuery({
    queryKey: ["admin", "tv", "liveAccessShortcut", picked && keyOf(picked)],
    queryFn: () => readNow(picked as LiveAccessSubjectRow),
    enabled: picked !== null,
    retry: false,
    // Read again each time someone is picked: what is saved builds on it.
    gcTime: 0,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
  });
  const refresh = useRefreshLiveAccess();
  const [review, setReview] = useState<LiveAccessReview | null>(null);
  const [changed, setChanged] = useState(false);
  const [error, setError] = useState("");
  const heading = useRef<HTMLHeadingElement>(null);
  const { pending, run } = useSingleFlight();

  const names = (ids: readonly string[]) =>
    joinList(collections.filter(({ id }) => ids.includes(id)).map(({ name }) => name));
  const ids = collections.map(({ id }) => id);
  const change = picked && now.data ? changeOf(now.data, ids, add) : null;
  const group: LiveAccessSubjectRow | null =
    picked && now.data?.group
      ? {
          ...picked,
          kind: "group",
          group_id: now.data.group.group_id,
          name: now.data.group.name,
          user_id: undefined,
        }
      : null;

  const pick = (row: LiveAccessSubjectRow) => {
    setError("");
    setPicked(row);
  };
  const fail = (cause: unknown) => {
    const stale = cause instanceof V2ProblemError && cause.status === 412;
    setReview(null);
    if (stale) void now.refetch();
    setError(
      stale
        ? t("web.admin.tv.liveAccess.shortcut.changedElsewhere")
        : readableErrorText(cause, t("web.admin.tv.liveAccess.editor.saveFailed")),
    );
  };
  const show = (next: LiveAccessReview, again: boolean) => {
    setReview(next);
    setChanged(again);
    heading.current?.focus();
  };
  const preview = () =>
    run(async () => {
      if (!picked || !now.data || !change?.body) return;
      setError("");
      try {
        show(await previewLiveAccessSetting(refOf(picked), now.data.setting, change.body), false);
      } catch (cause) {
        fail(cause);
      }
    });
  const save = () =>
    run(async () => {
      if (!picked || !now.data || !change?.body || !review) return;
      try {
        await saveLiveAccessSetting(refOf(picked), now.data.setting, change.body, review);
      } catch (cause) {
        const next = reviewOfError(cause);
        if (next) show(next, true);
        else fail(cause);
        return;
      }
      toast.success(t("web.admin.tv.liveAccess.editor.saved"));
      void refresh();
      onSaved();
      onClose();
    });

  const rows = subjects.data?.pages.flatMap((page) => page.items) ?? [];
  const listed =
    picked && !rows.some((row) => keyOf(row) === keyOf(picked)) ? [picked, ...rows] : rows;
  const notes = change && picked && now.data && (
    <Outcome
      picked={picked}
      group={group}
      now={now.data}
      change={change}
      collections={collections}
      add={add}
      pending={pending}
      onInstead={pick}
    />
  );

  return (
    <Dialog open onOpenChange={(open) => !open && !pending && onClose()}>
      <DialogContent
        className={cn(
          "grid-rows-[auto_minmax(0,1fr)_auto] gap-0 overflow-hidden p-0 sm:max-w-xl",
          TOUCH_TARGETS,
        )}
        aria-describedby={undefined}
      >
        <DialogHeader className="px-6 pt-6 pb-4">
          <DialogTitle ref={heading} tabIndex={-1} className="wrap-anywhere outline-none">
            {review && picked
              ? t(
                  add
                    ? "web.admin.tv.liveAccess.shortcut.reviewAdd"
                    : "web.admin.tv.liveAccess.shortcut.reviewRemove",
                  {
                    collections: names(ids.filter((id) => !change?.unchanged.includes(id))),
                    name: picked.name,
                  },
                )
              : title}
          </DialogTitle>
        </DialogHeader>
        <div className="overlay-scroll min-h-0 space-y-4 overflow-y-auto px-6 pb-5 text-sm">
          {review && picked ? (
            <>
              {changed ? <p role="status">{t("web.admin.tv.liveAccess.review.changed")}</p> : null}
              <LiveAccessReviewList
                review={review}
                detached={group ? { user: picked.name, group: group.name } : undefined}
              />
            </>
          ) : (
            <>
              <p className="font-medium wrap-anywhere">{names(ids)}</p>
              <Input
                type="search"
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder={t("web.admin.tv.liveAccess.shortcut.find")}
                aria-label={t("web.admin.tv.liveAccess.shortcut.find")}
              />
              {subjects.isError ? (
                <p role="alert">{t("web.admin.tv.liveAccess.sees.failed")}</p>
              ) : subjects.isLoading ? (
                <Skeleton className="h-32 w-full" />
              ) : listed.length === 0 ? (
                <p role="status" className="text-muted-foreground">
                  {t("web.admin.tv.liveAccess.editor.nothingFound")}
                </p>
              ) : (
                <fieldset disabled={pending} className="min-w-0">
                  <legend className="sr-only">{t("web.admin.tv.liveAccess.shortcut.who")}</legend>
                  <div className="divide-border/60 overlay-scroll max-h-64 divide-y overflow-y-auto rounded-lg border">
                    {listed.map((row) => (
                      <label
                        key={keyOf(row)}
                        className="hover:bg-surface-hover has-focus-visible:bg-surface-hover flex min-h-10 cursor-pointer items-center gap-3 px-3 py-1.5"
                      >
                        <input
                          type="radio"
                          name="live-access-who"
                          className="accent-primary size-4 shrink-0"
                          checked={picked !== null && keyOf(picked) === keyOf(row)}
                          onChange={() => pick(row)}
                        />
                        <span className="min-w-0 flex-1 wrap-anywhere">
                          <bdi>{row.name}</bdi>
                          <span className="text-muted-foreground">
                            {SEP}
                            {row.kind === "user" && row.mode === "group"
                              ? t("web.admin.tv.liveAccess.shortcut.user")
                              : kindOf(row)}
                          </span>
                        </span>
                      </label>
                    ))}
                  </div>
                </fieldset>
              )}
              {subjects.hasNextPage ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={subjects.isFetchingNextPage}
                  onClick={() => void subjects.fetchNextPage()}
                >
                  {t("web.admin.tv.liveAccess.sees.more")}
                </Button>
              ) : null}
              <p className="text-muted-foreground text-xs">
                {t("web.admin.tv.liveAccess.shortcut.regular")}
              </p>
            </>
          )}
          {review ? null : (
            <div aria-live="polite" className="space-y-2">
              {picked && now.isFetching ? <Skeleton className="h-10 w-full" /> : notes}
              {picked && now.isError && !now.isFetching ? (
                <div role="alert" className="space-y-2">
                  <p>{t("web.admin.tv.liveAccess.card.loadFailed")}</p>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => void now.refetch()}
                  >
                    {t("common.tryAgain")}
                  </Button>
                </div>
              ) : null}
            </div>
          )}
          {error ? (
            <p role="alert" className="text-destructive">
              {error}
            </p>
          ) : null}
        </div>
        <DialogFooter className="border-border/70 flex-row flex-wrap items-center justify-end border-t px-6 py-4">
          <Button
            type="button"
            variant="outline"
            disabled={pending}
            onClick={() => (review ? setReview(null) : onClose())}
          >
            {t(review ? "common.back" : "common.cancel")}
          </Button>
          {review ? (
            <Button type="button" disabled={pending} onClick={() => void save()}>
              {t("web.admin.tv.liveAccess.editor.save")}
            </Button>
          ) : (
            <Button
              type="button"
              disabled={pending || now.isFetching || !change?.body}
              onClick={() => void preview()}
            >
              {t("web.admin.tv.liveAccess.editor.reviewButton")}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** What picking someone means, before the review: nothing to do, more than was asked for, or less. */
function Outcome({
  picked,
  group,
  now,
  change,
  collections,
  add,
  pending,
  onInstead,
}: {
  picked: LiveAccessSubjectRow;
  /** The group a user follows. */
  group: LiveAccessSubjectRow | null;
  now: Now;
  change: Change;
  collections: readonly AdminTvCollection[];
  add: boolean;
  /** A review or save for picked is under way. */
  pending: boolean;
  onInstead: (group: LiveAccessSubjectRow) => void;
}) {
  const t = useT();
  const { reason, unchanged, body } = change;
  const fits = new Map(now.draft?.collections.map((fit) => [fit.collection_id, fit]));
  return (
    <>
      {reason === "all" ? (
        add ? (
          <p>{t("web.admin.tv.liveAccess.shortcut.hasAll", { name: picked.name })}</p>
        ) : (
          <p>
            {t("web.admin.tv.liveAccess.shortcut.chooseFirst", {
              name: (group ?? picked).name,
              person: () => <SubjectLink subject={group ?? picked} />,
            })}
          </p>
        )
      ) : null}
      {reason === "group" && group ? (
        <p>
          {t("web.admin.tv.liveAccess.shortcut.throughGroup", {
            name: picked.name,
            group: group.name,
          })}
        </p>
      ) : null}
      {group && body ? (
        <p>
          {t("web.admin.tv.liveAccess.review.detached", { user: picked.name, group: group.name })}
        </p>
      ) : null}
      {group && (body || reason === "group") ? (
        <Button
          type="button"
          variant="link"
          className="text-foreground h-auto p-0 whitespace-normal underline"
          disabled={pending}
          onClick={() => onInstead(group)}
        >
          {t(
            add
              ? "web.admin.tv.liveAccess.shortcut.addInstead"
              : "web.admin.tv.liveAccess.shortcut.removeInstead",
            { group: group.name },
          )}
        </Button>
      ) : null}
      {unchanged.length > 0 ? (
        <p>
          {t("web.admin.tv.liveAccess.shortcut.unchanged", {
            collections: joinList(
              collections.filter(({ id }) => unchanged.includes(id)).map(({ name }) => name),
            ),
          })}
        </p>
      ) : null}
      {picked.kind === "profile" && add
        ? collections.map(({ id, name }) => {
            const fit = fits.get(id);
            return fit && !unchanged.includes(id) ? (
              <p key={id}>
                <bdi>{name}</bdi>
                {SEP}
                <CollectionNote
                  collection={fit}
                  ticked={false}
                  profile={{
                    user: picked.user_name ?? "",
                    rating: now.draft?.content_rating ?? "",
                  }}
                />
              </p>
            ) : null;
          })
        : null}
    </>
  );
}
