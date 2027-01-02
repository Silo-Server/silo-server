import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ChevronRight } from "lucide-react";
import { toast } from "sonner";

import type { AdminTvSource } from "@/api/v2/adminTvLive";
import type { AdminTvChannel, Guarded } from "@/api/v2/adminTv";
import type { AccessSubjectRef } from "@/api/v2/adminTvAccess";
import {
  draftLiveAccess,
  LIVE_ACCESS_MAX_TARGETS,
  liveAccessTargetKey,
  previewLiveAccessSetting,
  reviewOfError,
  saveLiveAccessSetting,
  type LiveAccessDraftCollection,
  type LiveAccessMode,
  type LiveAccessProfileChannel,
  type LiveAccessSetting,
  type LiveAccessSettingBody,
  type LiveAccessTarget,
} from "@/api/v2/adminTvLiveAccess";
import type { LiveAccessReview } from "@/api/v2/liveAccessReview";
import { readableErrorText, V2ProblemError } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import { Skeleton } from "@/components/ui/skeleton";
import {
  useLiveAccessDraft,
  useLiveAccessProfileChannels,
  useRefreshLiveAccess,
} from "@/hooks/queries/admin/liveAccess";
import { tvSearchText, useAdminTvSources } from "@/hooks/queries/admin/tv";
import { useAccessChannels, useAccessSourceGroups } from "@/hooks/queries/admin/tvAccess";
import { useDebounce } from "@/hooks/useDebounce";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";

import { LiveAccessReviewList } from "./LiveAccessReviewList";
import { useTargetNames } from "./targetText";

const SEARCH_DEBOUNCE_MS = 250;
/** How many playlist groups show before there is a search. */
const GROUPS_WITHOUT_SEARCH = 6;

export interface LiveAccessEditorProps {
  subject: AccessSubjectRef;
  name: string;
  setting: Guarded<LiveAccessSetting>;
  /** The user of a kids or limited profile. */
  user?: string;
  onClose: () => void;
  onCloseAutoFocus?: (event: Event) => void;
}

const targetOf = ({
  kind,
  source_id,
  group,
  collection_id,
  channel_id,
  name,
}: LiveAccessTarget) => ({ kind, source_id, group, collection_id, channel_id, name });

/**
 * Chooses the live channels of an access group, a user, or a kids or limited
 * profile: everything ticked adds up. Saving takes two steps, the choice and a
 * review of who gains and loses which channels.
 */
export function LiveAccessEditor({
  subject,
  name,
  setting: read,
  user,
  onClose,
  onCloseAutoFocus,
}: LiveAccessEditorProps) {
  const t = useT();
  // The draft belongs to what was read when it began: a later answer must not
  // lend it a newer ETag, which would overwrite somebody else's change.
  const [setting] = useState(read);
  const refresh = useRefreshLiveAccess();
  const sources = useAdminTvSources({ everyMs: false });
  const profile = subject.kind === "profile" ? subject : undefined;
  const saved = setting.value;
  // “Choose what to include” starts as a copy of what they have now.
  const group = saved.group;
  const now = saved.mode === "group" && group ? group : saved;
  const [mode, setMode] = useState<LiveAccessMode>(saved.mode);
  const [chosen, setChosen] = useState<LiveAccessTarget[] | null>(
    now.mode === "all" ? null : now.targets.map(targetOf),
  );
  const everySource: LiveAccessTarget[] = [
    { kind: "virtual" },
    ...(sources.data ?? []).map(
      (source): LiveAccessTarget => ({ kind: "source", source_id: source.id, name: source.name }),
    ),
  ];
  const targets = chosen ?? everySource;
  const [review, setReview] = useState<LiveAccessReview | null>(null);
  const [reviewing, setReviewing] = useState(false);
  const [changed, setChanged] = useState(false);
  const [openUnrated, setOpenUnrated] = useState(false);
  const [error, setError] = useState("");
  const [confirming, setConfirming] = useState(false);
  // What was replaced by its channels, one by one.
  const [splits, setSplits] = useState<{ target: LiveAccessTarget; label: string }[]>([]);
  const title = useRef<HTMLHeadingElement>(null);
  const { pending, run } = useSingleFlight();

  const key = (items: readonly LiveAccessTarget[]) =>
    items.map(liveAccessTargetKey).sort().join("|");
  const dirty =
    mode !== saved.mode ||
    (mode === "chosen" && (chosen === null || key(targets) !== key(saved.targets)));
  useReportUnsavedChanges(dirty, pending);
  const nothing = mode === "chosen" && !profile && targets.length === 0;

  const effective = mode === "group" ? (group?.mode ?? "none") : mode;
  const draft = useLiveAccessDraft(
    {
      mode: effective,
      targets:
        effective !== "chosen"
          ? []
          : mode === "group"
            ? (group?.targets ?? []).map(targetOf)
            : targets,
      profile: profile && { userId: profile.userId, profileId: profile.profileId },
    },
    chosen !== null || sources.isSuccess,
  );

  const body = (open: boolean): LiveAccessSettingBody => ({
    mode,
    ...(mode === "chosen" ? { targets: targets.map(targetOf) } : {}),
    ...(open ? { open_unrated: true } : {}),
  });
  const fail = (cause: unknown) => {
    const stale = cause instanceof V2ProblemError && cause.status === 412;
    if (stale) void refresh();
    setError(
      stale
        ? t("web.admin.tv.liveAccess.editor.changedElsewhere")
        : readableErrorText(cause, t("web.admin.tv.liveAccess.editor.saveFailed")),
    );
  };
  const preview = (open: boolean) =>
    run(async () => {
      setError("");
      setReviewing(true);
      try {
        setReview(await previewLiveAccessSetting(subject, setting, body(open)));
        setOpenUnrated(open);
        setChanged(false);
        title.current?.focus();
      } catch (cause) {
        fail(cause);
      } finally {
        setReviewing(false);
      }
    });
  const save = () =>
    run(async () => {
      if (!review) return;
      setError("");
      try {
        await saveLiveAccessSetting(subject, setting, body(openUnrated), review);
      } catch (cause) {
        const next = reviewOfError(cause);
        if (next) {
          setReview(next);
          setChanged(true);
          title.current?.focus();
        } else fail(cause);
        return;
      }
      toast.success(t("web.admin.tv.liveAccess.editor.saved"));
      void refresh();
      onClose();
    });

  const held = new Set(targets.map(liveAccessTargetKey));
  const has = (target: LiveAccessTarget) => held.has(liveAccessTargetKey(target));
  const toggle = (target: LiveAccessTarget, on: boolean) => {
    const rest = targets.filter((t) => liveAccessTargetKey(t) !== liveAccessTargetKey(target));
    setChosen(on ? [...rest, target] : rest);
  };
  const replace = (gone: LiveAccessTarget, next: LiveAccessTarget) => {
    const keys = [gone, next].map(liveAccessTargetKey);
    setChosen([...targets.filter((t) => !keys.includes(liveAccessTargetKey(t))), next]);
  };
  // For an answer that comes after more was ticked.
  const latest = useRef(targets);
  useEffect(() => {
    latest.current = targets;
  });
  const split = (gone: LiveAccessTarget, label: string) =>
    run(async () => {
      setError("");
      try {
        const answer = await draftLiveAccess(
          {
            mode: "chosen",
            targets: targets.map(targetOf),
            expand: targetOf(gone),
            user_id: profile?.userId,
            profile_id: profile?.profileId,
          },
          setting.profileContext,
        );
        const rest = latest.current.filter(
          (t) => liveAccessTargetKey(t) !== liveAccessTargetKey(gone),
        );
        if (rest.length === latest.current.length) return;
        const names = new Map(answer.channel_details.map((c) => [c.id, c.name]));
        const singles = answer.single.channel_ids.map(
          (id): LiveAccessTarget => ({ kind: "channel", channel_id: id, name: names.get(id) }),
        );
        const keys = new Set(singles.map(liveAccessTargetKey));
        const next = [...rest.filter((t) => !keys.has(liveAccessTargetKey(t))), ...singles];
        // No more than a save takes, and no fewer than there are: the answer names so many at most.
        const most = Math.max(LIVE_ACCESS_MAX_TARGETS, saved.targets.length);
        if (next.length > most || singles.length < answer.single.count) {
          setError(t("web.admin.tv.liveAccess.editor.splitTooMany", { name: label }));
          return;
        }
        setChosen(next);
        setSplits((old) => [...old, { target: gone, label }]);
      } catch (cause) {
        fail(cause);
      }
    });
  const picker: Picker = {
    targets,
    has,
    toggle,
    replace,
    split: (gone, label) => void split(gone, label),
    sources: sources.data ?? [],
    virtualChannels: draft.data?.virtual_channels,
  };
  const stopped = splits.filter(({ target }) => !has(target));
  const blocked = saved.targets.some((target) => target.unrated_blocked && has(target));

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (open || pending) return;
        if (dirty) setConfirming(true);
        else onClose();
      }}
    >
      <DialogContent
        className={cn(
          "grid-rows-[auto_minmax(0,1fr)_auto] gap-0 overflow-hidden p-0 sm:max-w-xl",
          TOUCH_TARGETS,
        )}
        aria-describedby={undefined}
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          title.current?.focus();
        }}
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <DialogHeader className="px-6 pt-6 pb-4">
          <DialogTitle ref={title} tabIndex={-1} className="outline-none">
            {review
              ? t("web.admin.tv.liveAccess.editor.reviewButton")
              : t("web.admin.tv.liveAccess.editor.title", { name })}
          </DialogTitle>
        </DialogHeader>
        <div className="overlay-scroll min-h-0 space-y-5 overflow-y-auto px-6 pb-5">
          {review ? (
            <>
              {changed ? (
                <p role="status" className="text-sm">
                  {t("web.admin.tv.liveAccess.review.changed")}
                </p>
              ) : null}
              <LiveAccessReviewList
                review={review}
                detached={
                  group && saved.mode === "group" && mode !== "group"
                    ? { user: name, group: group.name }
                    : undefined
                }
              />
              {blocked ? (
                <OpenUnrated
                  checked={openUnrated}
                  disabled={pending}
                  onChange={(open) => void preview(open)}
                />
              ) : null}
            </>
          ) : (
            // What is ticked stays as it is while its review is worked out.
            <fieldset disabled={reviewing} className="min-w-0 space-y-5">
              {profile ? (
                <Automatic draft={draft.data} user={user ?? ""} />
              ) : (
                <Modes mode={mode} onChange={setMode} group={group?.name} />
              )}
              {profile || mode === "chosen" ? (
                <>
                  <MissingGroups picker={picker} saved={now} />
                  <Collections
                    picker={picker}
                    collections={draft.data?.collections}
                    profile={
                      profile && { user: user ?? "", rating: draft.data?.content_rating ?? "" }
                    }
                  />
                  {profile ? null : <Sources picker={picker} loading={sources.isLoading} />}
                  <SingleChannels
                    picker={picker}
                    profile={
                      profile && {
                        userId: profile.userId,
                        profileId: profile.profileId,
                        user: user ?? "",
                        rating: draft.data?.content_rating ?? "",
                      }
                    }
                  />
                </>
              ) : null}
            </fieldset>
          )}
          {profile || mode === "chosen"
            ? stopped.map(({ target, label }) => (
                <p key={liveAccessTargetKey(target)} className="text-sm">
                  {t("web.admin.tv.liveAccess.editor.splitNote", { subject: name, name: label })}
                </p>
              ))
            : null}
          {error ? (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
        </div>
        <DialogFooter className="border-border/70 flex-row flex-wrap items-center justify-end border-t px-6 py-4">
          {review ? (
            <>
              <Button
                type="button"
                variant="outline"
                disabled={pending}
                onClick={() => {
                  setReview(null);
                  setOpenUnrated(false);
                  setError("");
                }}
              >
                {t("common.back")}
              </Button>
              <Button type="button" disabled={pending} onClick={() => void save()}>
                {t("web.admin.tv.liveAccess.editor.save")}
              </Button>
            </>
          ) : (
            <>
              <p role="status" className="text-muted-foreground me-auto min-w-0 text-sm">
                {nothing
                  ? t("web.admin.tv.liveAccess.editor.nothingChosen")
                  : draft.data
                    ? t("web.admin.tv.liveAccess.count.channels", {
                        count: draft.data.channels,
                        count_text: numberText(draft.data.channels),
                      })
                    : null}
              </p>
              <Button
                type="button"
                variant="outline"
                disabled={pending}
                onClick={() => (dirty ? setConfirming(true) : onClose())}
              >
                {t("common.cancel")}
              </Button>
              <Button
                type="button"
                disabled={pending || !dirty || nothing || (chosen === null && !sources.isSuccess)}
                onClick={() => void preview(false)}
              >
                {t("web.admin.tv.liveAccess.editor.reviewButton")}
              </Button>
            </>
          )}
        </DialogFooter>
        <ConfirmDialog
          open={confirming}
          onOpenChange={setConfirming}
          title={t("web.admin.tv.liveAccess.editor.discardTitle")}
          description={t("web.admin.tv.liveAccess.editor.discardText")}
          cancelLabel={t("web.admin.tv.liveAccess.editor.keep")}
          confirmLabel={t("web.admin.tv.liveAccess.editor.discard")}
          variant="destructive"
          onConfirm={onClose}
        />
      </DialogContent>
    </Dialog>
  );
}

/** The ticked targets, and how a section changes them. */
interface Picker {
  targets: readonly LiveAccessTarget[];
  has: (target: LiveAccessTarget) => boolean;
  toggle: (target: LiveAccessTarget, on: boolean) => void;
  replace: (gone: LiveAccessTarget, next: LiveAccessTarget) => void;
  /** Puts a target's channels, each on its own, in its place. */
  split: (gone: LiveAccessTarget, label: string) => void;
  virtualChannels?: number;
  sources: readonly AdminTvSource[];
}

function Modes({
  mode,
  onChange,
  group,
}: {
  mode: LiveAccessMode;
  onChange: (mode: LiveAccessMode) => void;
  group?: string;
}) {
  const t = useT();
  const choices: [LiveAccessMode, string][] = [
    ...(group !== undefined
      ? ([["group", t("web.admin.tv.liveAccess.card.sameAs", { name: group })]] as [
          LiveAccessMode,
          string,
        ][])
      : []),
    ["all", t("web.admin.tv.liveAccess.mode.all")],
    ["chosen", t("web.admin.tv.liveAccess.mode.chosen")],
    ["none", t("web.admin.tv.liveAccess.mode.none")],
  ];
  return (
    <div className="space-y-2">
      {group !== undefined ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.tv.liveAccess.editor.replacesGroup")}
        </p>
      ) : null}
      <RadioGroup
        value={mode}
        onValueChange={(value) => onChange(value as LiveAccessMode)}
        aria-label={t("web.admin.tv.liveAccess.editor.choices")}
        className="gap-2"
      >
        {choices.map(([value, label]) => (
          <RadioCardItem key={value} value={value} label={label} className="py-2" />
        ))}
      </RadioGroup>
    </div>
  );
}

function Automatic({
  draft,
  user,
}: {
  draft: ReturnType<typeof useLiveAccessDraft>["data"];
  user: string;
}) {
  const t = useT();
  if (!draft) return <Skeleton className="h-20 w-full" />;
  const rating = draft.content_rating;
  const names = new Map(draft.channel_details.map((channel) => [channel.id, channel.name]));
  const shown = joinList(draft.automatic.channel_ids.map((id) => names.get(id) ?? id));
  const rest = draft.automatic.count - draft.automatic.channel_ids.length;
  return (
    <section className="space-y-1.5 text-sm">
      <h3 className="font-semibold">
        {rating
          ? t("web.admin.tv.liveAccess.editor.automaticTitle", { rating })
          : t("web.admin.tv.liveAccess.editor.automaticTitleAny")}
      </h3>
      <p className="text-muted-foreground">{t("web.admin.tv.liveAccess.editor.automaticNew")}</p>
      <p className="wrap-anywhere">
        {draft.automatic.count === 0
          ? t("web.admin.tv.liveAccess.editor.automaticNone")
          : rest > 0
            ? t("web.admin.tv.liveAccess.review.more", {
                names: shown,
                count_text: numberText(rest),
              })
            : shown}
      </p>
      <p className="text-muted-foreground">
        {rating
          ? t("web.admin.tv.liveAccess.editor.automaticHint", { user, rating })
          : t("web.admin.tv.liveAccess.editor.automaticHintAny", { user })}
      </p>
    </section>
  );
}

/** Ticked playlist groups their playlist no longer has, and what to have instead. */
function MissingGroups({
  picker,
  saved,
}: {
  picker: Picker;
  saved: Pick<LiveAccessSetting, "targets">;
}) {
  const gone = saved.targets.filter(
    (target) => target.kind === "source_group" && target.channels === 0 && picker.has(target),
  );
  return gone.map((target) => (
    <MissingGroup key={liveAccessTargetKey(target)} target={target} picker={picker} />
  ));
}

function MissingGroup({ target, picker }: { target: LiveAccessTarget; picker: Picker }) {
  const t = useT();
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  // It may have channels that are only switched off. Looks until it is found or
  // there are no more: other groups can have its name in theirs.
  const same = useAccessSourceGroups(
    target.source_id ?? "",
    tvSearchText(target.group ?? ""),
    true,
  );
  const exists = same.data?.pages.some((page) =>
    page.items.some((item) => item.name === target.group),
  );
  const { hasNextPage, isFetching, isError, fetchNextPage } = same;
  useEffect(() => {
    if (!exists && hasNextPage && !isFetching && !isError) void fetchNextPage();
  }, [exists, hasNextPage, isFetching, isError, fetchNextPage]);
  const gone = same.isSuccess && !exists && !hasNextPage;
  const groups = useAccessSourceGroups(target.source_id ?? "", wanted, gone);
  const items = groups.data?.pages.flatMap((page) => page.items) ?? [];
  if (!gone) return null;
  return (
    <div role="alert" className="border-destructive/40 space-y-2 rounded-lg border p-3 text-sm">
      <p className="wrap-anywhere">
        {t("web.admin.tv.liveAccess.editor.groupGone", {
          group: target.group ?? "",
          source: target.name || t("web.admin.tv.liveAccess.names.gone"),
        })}
      </p>
      {search || groups.hasNextPage ? (
        <Input
          type="search"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          placeholder={t("web.admin.tv.liveAccess.editor.findGroup")}
          aria-label={t("web.admin.tv.liveAccess.editor.findGroup")}
        />
      ) : null}
      <select
        className="border-input bg-background h-9 w-full rounded-md border px-2"
        aria-label={t("web.admin.tv.liveAccess.editor.replaceGroup", { group: target.group ?? "" })}
        value=""
        onChange={(event) => {
          const picked = event.target.value;
          if (picked === "remove") picker.toggle(target, false);
          else if (picked.startsWith("group:"))
            picker.replace(target, { ...target, group: picked.slice("group:".length) });
        }}
      >
        <option value="">{t("web.admin.tv.liveAccess.editor.chooseGroup")}</option>
        {items.map((item) => (
          <option key={item.name} value={`group:${item.name}`}>
            {item.name}
          </option>
        ))}
        <option value="remove">{t("web.admin.tv.liveAccess.editor.removeGroup")}</option>
      </select>
    </div>
  );
}

function Collections({
  picker,
  collections,
  profile,
}: {
  picker: Picker;
  collections?: readonly LiveAccessDraftCollection[];
  profile?: { user: string; rating: string };
}) {
  const t = useT();
  const sourceName = (id: string) =>
    id === "virtual"
      ? t("web.admin.tv.liveAccess.names.allVirtual")
      : (picker.sources.find((source) => source.id === id)?.name ?? id);
  if (!collections) return <Skeleton className="h-24 w-full" />;
  const rows = collections
    .map((collection) => ({
      collection,
      target: {
        kind: "collection",
        collection_id: collection.collection_id,
        name: collection.name,
      } satisfies LiveAccessTarget,
    }))
    // One that gives a limited profile nothing isn't offered.
    .filter(
      ({ collection, target }) =>
        !profile || picker.has(target) || collection.adds + collection.waiting > 0,
    );
  if (rows.length === 0) return null;
  return (
    <Section title={t("web.admin.tv.liveAccess.editor.collections")}>
      {rows.map(({ collection, target }) => (
        <Row
          key={collection.collection_id}
          picker={picker}
          target={target}
          label={collection.name}
          note={
            profile ? (
              <CollectionNote
                collection={collection}
                ticked={picker.has(target)}
                profile={profile}
              />
            ) : collection.covered_by ? (
              t("web.admin.tv.liveAccess.editor.alreadyIncluded", {
                name: sourceName(collection.covered_by),
              })
            ) : (
              <Count channels={collection.channels} />
            )
          }
          inside={{ collectionId: collection.collection_id }}
        />
      ))}
    </Section>
  );
}

/** “Adds 4 of 7 · 1 waiting”: what of a collection a limited profile gets. */
function CollectionNote({
  collection,
  ticked,
  profile,
}: {
  collection: LiveAccessDraftCollection;
  ticked: boolean;
  profile: { user: string; rating: string };
}) {
  const t = useT();
  const parts = [
    t(ticked ? "web.admin.tv.liveAccess.editor.accessTo" : "web.admin.tv.liveAccess.editor.adds", {
      // Adding it gives no channel the profile already has through its limit.
      ready_text: numberText(ticked ? collection.ready : collection.adds),
      total_text: numberText(collection.channels),
    }),
  ];
  const count = (n: number) => ({ count_text: numberText(n) });
  if (collection.waiting)
    parts.push(t("web.admin.tv.liveAccess.editor.waiting", count(collection.waiting)));
  if (collection.not_in_account)
    parts.push(
      t(
        collection.above_limit || collection.off || collection.waiting
          ? "web.admin.tv.liveAccess.editor.userMissing"
          : "web.admin.tv.liveAccess.editor.userMissingRest",
        { user: profile.user, ...count(collection.not_in_account) },
      ),
    );
  if (collection.above_limit)
    parts.push(
      t("web.admin.tv.liveAccess.editor.above", {
        rating: profile.rating,
        ...count(collection.above_limit),
      }),
    );
  if (collection.off) parts.push(t("web.admin.tv.liveAccess.editor.off", count(collection.off)));
  return parts.join(" · ");
}

function Sources({ picker, loading }: { picker: Picker; loading: boolean }) {
  const t = useT();
  if (loading) return <Skeleton className="h-24 w-full" />;
  return (
    <Section title={t("web.admin.tv.liveAccess.editor.sources")}>
      <Row
        picker={picker}
        target={{ kind: "virtual" }}
        label={t("web.admin.tv.liveAccess.names.allVirtual")}
        note={
          picker.virtualChannels === undefined ? undefined : (
            <Count channels={picker.virtualChannels} />
          )
        }
      />
      {picker.sources.map((source) => (
        <div key={source.id}>
          <Row
            picker={picker}
            target={{ kind: "source", source_id: source.id, name: source.name }}
            label={source.name}
            note={<Count channels={source.channel_count} />}
          />
          {source.kind === "playlist" ? <PlaylistGroups picker={picker} source={source} /> : null}
        </div>
      ))}
    </Section>
  );
}

function PlaylistGroups({ picker, source }: { picker: Picker; source: AdminTvSource }) {
  const t = useT();
  const id = useId();
  // Opens by itself when one of its groups is ticked.
  const [open, setOpen] = useState(() =>
    picker.targets.some(
      (target) => target.kind === "source_group" && target.source_id === source.id,
    ),
  );
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const read = useAccessSourceGroups(source.id, wanted, open);
  const groups = read.data?.pages.flatMap((page) => page.items) ?? [];
  const included = picker.has({ kind: "source", source_id: source.id });
  return (
    <div className="ps-9 pe-3 pb-2">
      <button
        type="button"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen(!open)}
        className="focus-visible:ring-ring flex items-center gap-1 rounded py-1 text-sm outline-none focus-visible:ring-2"
      >
        <ChevronRight
          aria-hidden
          className={cn("size-4 transition-transform", open && "rotate-90 rtl:-rotate-90")}
        />
        {t("web.admin.tv.liveAccess.editor.playlistGroups")}
      </button>
      <div id={id} hidden={!open} className="space-y-1">
        {open ? (
          <>
            {search || groups.length > GROUPS_WITHOUT_SEARCH ? (
              <Input
                type="search"
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder={t("web.admin.tv.liveAccess.editor.findGroup")}
                aria-label={t("web.admin.tv.liveAccess.editor.findGroup")}
              />
            ) : null}
            {read.isLoading ? <Skeleton className="h-16 w-full" /> : null}
            {groups.map((item) => (
              <Row
                key={item.name}
                picker={picker}
                target={{
                  kind: "source_group",
                  source_id: source.id,
                  group: item.name,
                  name: source.name,
                }}
                label={item.name}
                included={included}
                note={
                  included ? (
                    t("web.admin.tv.liveAccess.editor.included", { name: source.name })
                  ) : (
                    <Count channels={item.channel_count} />
                  )
                }
                inside={{ sourceId: source.id, group: item.name }}
              />
            ))}
            {read.isSuccess && groups.length === 0 ? (
              <p role="status" className="text-muted-foreground text-sm">
                {t("web.admin.tv.liveAccess.editor.nothingFound")}
              </p>
            ) : null}
            {read.hasNextPage ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={read.isFetchingNextPage}
                onClick={() => void read.fetchNextPage()}
              >
                {t("web.admin.tv.liveAccess.sees.more")}
              </Button>
            ) : null}
            <p className="text-muted-foreground text-xs">
              {t("web.admin.tv.liveAccess.editor.groupsHint")}
            </p>
          </>
        ) : null}
      </div>
    </div>
  );
}

interface LimitedProfile {
  userId: string;
  profileId: string;
  user: string;
  rating: string;
}

/** A channel a search found. */
interface FoundChannel {
  id: string;
  name: string;
  note: string;
  /** It can't be added. */
  blocked?: boolean;
  /** It is there already, through `given` or automatically. */
  included?: boolean;
  given?: LiveAccessTarget[];
}

function SingleChannels({ picker, profile }: { picker: Picker; profile?: LimitedProfile }) {
  const t = useT();
  const box = useRef<HTMLDivElement>(null);
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const all = useAccessChannels(wanted, wanted !== "" && !profile);
  const own = useLiveAccessProfileChannels(
    { userId: profile?.userId ?? "", profileId: profile?.profileId ?? "" },
    wanted,
    wanted !== "" && profile !== undefined,
  );
  const { nameOf } = useTargetNames();
  const ticked = picker.targets.filter((target) => target.kind === "channel");

  const through = (given: LiveAccessTarget[]) =>
    t("web.admin.tv.liveAccess.editor.includedThrough", { name: joinList(given.map(nameOf)) });

  /** A channel of a limited profile's search: what gives it, or why it can't be added. */
  const ofProfile = (channel: LiveAccessProfileChannel, limited: LimitedProfile): FoundChannel => {
    const { id, name } = channel;
    if (channel.reason === "group" || channel.reason === "account")
      return {
        id,
        name,
        note: t("web.admin.tv.liveAccess.editor.userNoAccess", { user: limited.user }),
        blocked: true,
      };
    if (channel.reason === "rating")
      return {
        id,
        name,
        note: t("web.admin.tv.liveAccess.editor.ratingAbove", { rating: limited.rating }),
        blocked: true,
      };
    if (channel.automatic)
      return {
        id,
        name,
        note: limited.rating
          ? t("web.admin.tv.liveAccess.editor.automaticWithin", { rating: limited.rating })
          : t("web.admin.tv.liveAccess.editor.automaticTitleAny"),
        included: true,
      };
    const given = channel.via.filter((target) => target.kind !== "channel" && picker.has(target));
    if (given.length > 0) return { id, name, note: through(given), included: true, given };
    return {
      id,
      name,
      note: channel.reason === "off" ? t("web.admin.tv.liveAccess.editor.channelOff") : "",
    };
  };
  /** A channel of any other search: its source, or what is ticked and gives it. */
  const ofServer = (channel: AdminTvChannel): FoundChannel => {
    const { id, name } = channel;
    const source = channel.live?.source;
    const given = picker.targets.filter(
      (target) =>
        (target.kind === "virtual" && channel.mode === "scheduled") ||
        (target.kind === "source" && target.source_id === source?.id) ||
        (target.kind === "source_group" &&
          target.source_id === source?.id &&
          target.group === channel.live?.source_group) ||
        (target.kind === "collection" &&
          channel.collection_ids.includes(target.collection_id ?? "")),
    );
    if (given.length > 0) return { id, name, note: through(given), included: true, given };
    return {
      id,
      name,
      note: channel.enabled
        ? (source?.name ?? t("web.admin.tv.liveAccess.names.virtual"))
        : t("web.admin.tv.liveAccess.editor.channelOff"),
    };
  };
  const found: FoundChannel[] = !wanted
    ? []
    : profile
      ? (own.data?.pages ?? [])
          .flatMap((page) => page.items)
          .map((channel) => ofProfile(channel, profile))
      : (all.data?.pages ?? []).flatMap((page) => page.items).map(ofServer);
  const read = profile ? own : all;
  const isTicked = (id: string) => ticked.some((target) => target.channel_id === id);
  const results = found.filter((channel) => !isTicked(channel.id));
  // The results come up under the search, which is often at the dialog's end.
  useEffect(() => {
    if (wanted && read.isSuccess) box.current?.scrollIntoView({ block: "nearest" });
  }, [wanted, read.isSuccess]);

  return (
    <section className="space-y-2">
      <h3 className="text-sm font-semibold">{t("web.admin.tv.liveAccess.editor.singles")}</h3>
      <Input
        type="search"
        value={search}
        onChange={(event) => setSearch(event.target.value)}
        placeholder={t("web.admin.tv.liveAccess.editor.findChannel")}
        aria-label={t("web.admin.tv.liveAccess.editor.findChannel")}
      />
      <span role="status" className="sr-only">
        {wanted && read.isSuccess
          ? t("web.admin.tv.liveAccess.editor.results", {
              count: found.length,
              count_text: numberText(found.length),
            })
          : ""}
      </span>
      {results.length + ticked.length > 0 ? (
        <div ref={box} className="divide-border/60 scroll-mb-4 divide-y rounded-lg border">
          {results.map((channel) => (
            <Row
              key={channel.id}
              picker={picker}
              target={{ kind: "channel", channel_id: channel.id, name: channel.name }}
              label={channel.name}
              note={channel.note}
              included={channel.included}
              blocked={channel.blocked ?? channel.included}
            >
              {channel.given
                // A playlist group is left whole: to leave some out, use a collection.
                ?.filter((target) => target.kind !== "source_group")
                .map((target) => (
                  <Button
                    key={liveAccessTargetKey(target)}
                    type="button"
                    variant="link"
                    className="text-foreground h-auto p-0 text-xs underline"
                    onClick={() => {
                      picker.split(target, nameOf(target));
                      setSearch("");
                    }}
                  >
                    {channel.given?.length === 1
                      ? t("web.admin.tv.liveAccess.editor.split")
                      : t("web.admin.tv.liveAccess.editor.splitNamed", { name: nameOf(target) })}
                  </Button>
                ))}
            </Row>
          ))}
          {ticked.map((target) => (
            <Row
              key={target.channel_id}
              picker={picker}
              target={target}
              label={nameOf(target)}
              note={found.find((channel) => channel.id === target.channel_id)?.note}
            />
          ))}
        </div>
      ) : null}
      {wanted && read.isSuccess && found.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.tv.liveAccess.editor.nothingFound")}
        </p>
      ) : null}
      {wanted && read.hasNextPage ? (
        <Button
          type="button"
          variant="ghost"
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

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-2">
      <h3 className="text-sm font-semibold">{title}</h3>
      <div className="divide-border/60 divide-y rounded-lg border">{children}</div>
    </section>
  );
}

function Count({ channels }: { channels: number }) {
  return useT()("web.admin.tv.liveAccess.count.channels", {
    count: channels,
    count_text: numberText(channels),
  });
}

/** One thing to tick, with a note, and for a collection or playlist group a way to see its channels. */
function Row({
  picker,
  target,
  label,
  note,
  included = false,
  blocked = included,
  inside,
  children,
}: {
  picker: Picker;
  target: LiveAccessTarget;
  label: string;
  note?: ReactNode;
  /** Something else that is ticked gives it: shown ticked, and not to be changed here. */
  included?: boolean;
  blocked?: boolean;
  inside?: { collectionId: string } | { sourceId: string; group: string };
  /** What else can be done with it. */
  children?: ReactNode;
}) {
  const t = useT();
  const id = useId();
  const [open, setOpen] = useState(false);
  const ticked = picker.has(target);
  return (
    <div>
      <div className="flex min-h-10 items-center gap-3 px-3 py-1.5 text-sm">
        {/* A long note goes under the name instead of squeezing it. */}
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3">
          <label className="flex min-w-32 flex-1 items-center gap-3">
            <Checkbox
              checked={included || ticked}
              disabled={blocked && !ticked}
              onCheckedChange={(on) => picker.toggle(target, on === true)}
              aria-describedby={note ? `${id}-note` : undefined}
            />
            <span className="min-w-0 flex-1 wrap-anywhere">
              <bdi>{label}</bdi>
            </span>
          </label>
          {note ? (
            <span id={`${id}-note`} className="text-muted-foreground ps-7 text-xs wrap-anywhere">
              {note}
            </span>
          ) : null}
        </div>
        {inside ? (
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            aria-expanded={open}
            aria-controls={id}
            aria-label={t("web.admin.tv.liveAccess.editor.channelsIn", { name: label })}
            onClick={() => setOpen(!open)}
          >
            <ChevronRight
              className={cn("transition-transform", open && "rotate-90 rtl:-rotate-90")}
            />
          </Button>
        ) : null}
      </div>
      {children ? <div className="flex flex-wrap gap-3 ps-10 pe-3 pb-2">{children}</div> : null}
      {inside ? (
        <div id={id} hidden={!open}>
          {open ? <Inside inside={inside} /> : null}
        </div>
      ) : null}
    </div>
  );
}

/** The names of the channels in a collection or playlist group. */
function Inside({
  inside,
}: {
  inside: { collectionId: string } | { sourceId: string; group: string };
}) {
  const t = useT();
  const read = useAccessChannels("", true, inside);
  const names = (read.data?.pages ?? []).flatMap((page) => page.items).map((c) => c.name);
  const total = read.data?.pages[0]?.counts.matching ?? 0;
  if (read.isLoading) return <Skeleton className="mx-3 mb-2 h-5" />;
  return (
    <p className="text-muted-foreground px-3 pb-2 text-xs wrap-anywhere">
      {names.length === 0
        ? t("web.admin.tv.liveAccess.editor.noChannelsIn")
        : total > names.length
          ? t("web.admin.tv.liveAccess.review.more", {
              names: joinList(names),
              count_text: numberText(total - names.length),
            })
          : joinList(names)}
    </p>
  );
}

function OpenUnrated({
  checked,
  disabled,
  onChange,
}: {
  checked: boolean;
  disabled: boolean;
  onChange: (open: boolean) => void;
}) {
  const t = useT();
  const hint = useId();
  return (
    <div className="border-border/60 border-t pt-4 text-sm">
      <label className="flex items-center gap-3 font-medium">
        <Checkbox
          checked={checked}
          disabled={disabled}
          onCheckedChange={(on) => onChange(on === true)}
          aria-describedby={hint}
        />
        {t("web.admin.tv.liveAccess.review.openUnrated")}
      </label>
      <p id={hint} className="text-muted-foreground mt-1 ps-7 text-xs">
        {t("web.admin.tv.liveAccess.review.openUnratedHint")}
      </p>
    </div>
  );
}
