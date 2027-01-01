import { useEffect, useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { X } from "lucide-react";
import { Link } from "react-router";
import { toast } from "sonner";

import { isCapturedProfileAuthorityActive } from "@/api/client";
import { adminTvScope, isTvEditConflict, tvFieldErrors, type Guarded } from "@/api/v2/adminTv";
import {
  accessSubjectKey,
  accessSubjectRefOf,
  accessTargetKey,
  getAdminTvAccess,
  replaceAdminTvAccess,
  TV_ACCESS_MAX_ALLOWANCES,
  type AccessSubjectRef,
  type AdminTvAccessAllowances,
  type AdminTvAccessTarget,
  type AdminTvAccessTargetKind,
} from "@/api/v2/adminTvAccess";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import {
  adminTvAccessKeys,
  useAdminTvAccess,
  useInvalidateAdminTvAccess,
} from "@/hooks/queries/admin/tvAccess";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { numberText, useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";
import { useCardEditing } from "@/pages/admin-users/detail/cardEditing";
import { DetailCard } from "@/pages/admin-users/detail/ui";
import { ReloadNotice, type ReloadOutcome } from "@/pages/admin-tv/tvPresentation";
import { focusHeading } from "@/pages/admin-tv/tvText";

import type { PickerOption } from "./pickerPage";
import { CollectionPicker, SourceGroupPicker, SourcePicker } from "./accessPickers";
import { TARGET_KINDS, useTargetText, type TargetNames } from "./accessText";
import { EveryoneNotice } from "./EveryoneNotice";

/** An allowance in the editor: its target, the names it is shown with, and what a read said of it. */
interface DraftItem {
  target: AdminTvAccessTarget;
  names: TargetNames;
  /** Enabled channels it holds now; unknown for one added since the read. */
  channels?: number;
  grantedAt?: string;
  grantedBy?: string;
}

function itemsOf(allowances: AdminTvAccessAllowances): DraftItem[] {
  return allowances.allowances.map((a) => ({
    target: a.target,
    names: { source: a.source_name, collection: a.collection_name },
    channels: a.channels,
    grantedAt: a.granted_at,
    grantedBy: a.granted_by_user_id,
  }));
}

/** How many targets one set adds or removes against another: what a guard counts as changes. */
function changesBetween(
  a: readonly { target: AdminTvAccessTarget }[],
  b: readonly { target: AdminTvAccessTarget }[],
): number {
  const left = new Set(a.map((item) => accessTargetKey(item.target)));
  const right = new Set(b.map((item) => accessTargetKey(item.target)));
  return (
    [...left].filter((key) => !right.has(key)).length +
    [...right].filter((key) => !left.has(key)).length
  );
}

/** The card's id among the cards of an account's Access & limits tab. */
const CARD_ID = "livetv";

/**
 * One subject's Live TV allowances: an access group's, an account's or a
 * profile's. Each target added or removed is saved at once, as the whole set,
 * guarded by the validator the read handed back. A save that failed leaves the
 * change as a draft, to save again or discard. One refused because the
 * set changed elsewhere reads the latest set at once and keeps this admin's
 * additions and removals on it, saying what changed. While access is open to
 * everyone the card says so and stays editable.
 *
 * Mount it keyed by its subject (`SubjectCard` does): a draft belongs to one
 * subject, and the card also refuses to use a draft of another.
 */
export function TvAllowancesCard({
  subject,
  description,
  group,
  headingLevel = 3,
  onDirtyChange,
}: {
  subject: AccessSubjectRef;
  description: string;
  /** The access group of an account, whose allowances its members have too. */
  group?: { id: string; name: string };
  headingLevel?: 2 | 3;
  /** Told when the card starts or stops holding unsaved changes. */
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const t = useT();
  const headingId = useId();
  const read = useAdminTvAccess(subject);
  const queryClient = useQueryClient();
  const invalidate = useInvalidateAdminTvAccess();
  const { active: editing, begin, end } = useCardEditing();
  const [draft, setDraft] = useState<{
    items: DraftItem[];
    base: Guarded<AdminTvAccessAllowances>;
  } | null>(null);
  const { pending: saving, run } = useSingleFlight();
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  const [reloadError, setReloadError] = useState("");
  const [error, setError] = useState("");
  // The last save did not go through: what is on screen waits for Save or Discard.
  const [unsaved, setUnsaved] = useState(false);
  const describe = useTargetText();

  const ours =
    draft !== null &&
    isCapturedProfileAuthorityActive(draft.base.profileContext) &&
    accessSubjectKey(accessSubjectRefOf(draft.base.value.subject)) === accessSubjectKey(subject);
  const active = ours ? draft : null;
  const base = active?.base ?? read.data;
  const items = active?.items ?? (base ? itemsOf(base.value) : []);
  const changes = active && base ? changesBetween(items, base.value.allowances) : 0;
  const dirty = changes > 0;
  // A merge after a 412 can hold more than a subject may: it saves only once trimmed.
  const overCap = items.length > TV_ACCESS_MAX_ALLOWANCES;
  const otherCardEditing = editing !== null && editing.id !== CARD_ID;

  useReportUnsavedChanges(dirty, saving);

  function edit(next: DraftItem[]) {
    if (!base) return;
    if (!changesBetween(next, base.value.allowances)) return discard();
    setError("");
    const mine = { items: next, base };
    setDraft(mine);
    void save(mine);
  }

  function discard() {
    setDraft(null);
    setUnsaved(false);
    setReloaded(null);
    setReloadError("");
    setError("");
  }

  function adopt(record: Guarded<AdminTvAccessAllowances>) {
    const scope = adminTvScope(record.profileContext);
    const queryKey = adminTvAccessKeys.subject(subject, scope);
    void queryClient.cancelQueries({ queryKey });
    queryClient.setQueryData(queryKey, record);
    invalidate(subject, scope);
  }

  /**
   * After a 412: read the latest set and lay this admin's changes over it.
   * A target this admin added or removed keeps that choice; every other one
   * takes the latest set's, so saving never undoes another admin's change.
   */
  async function reconcile(mine: { items: DraftItem[]; base: Guarded<AdminTvAccessAllowances> }) {
    setReloadError("");
    let fresh: Guarded<AdminTvAccessAllowances>;
    try {
      fresh = await getAdminTvAccess(subject, mine.base.profileContext);
    } catch (err) {
      setReloadError(readableErrorText(err, t("web.admin.tv.access.card.reloadFailed")));
      return;
    }
    adopt(fresh);
    const before = new Map(
      itemsOf(mine.base.value).map((item) => [accessTargetKey(item.target), item]),
    );
    const wanted = new Map(mine.items.map((item) => [accessTargetKey(item.target), item]));
    const theirs = new Map(
      itemsOf(fresh.value).map((item) => [accessTargetKey(item.target), item]),
    );
    const next: DraftItem[] = [];
    const outcome: ReloadOutcome = { updated: [], kept: [], overwrites: [] };
    for (const key of new Set([...before.keys(), ...wanted.keys(), ...theirs.keys()])) {
      const item = theirs.get(key) ?? wanted.get(key) ?? before.get(key);
      if (!item) continue;
      const changedHere = wanted.has(key) !== before.has(key);
      const changedThere = theirs.has(key) !== before.has(key);
      const keep = changedHere ? wanted.has(key) : theirs.has(key);
      if (keep) next.push(item);
      const text = describe(item.target, item.names);
      if (!changedHere && changedThere) outcome.updated.push(text);
      else if (changedHere && wanted.has(key) !== theirs.has(key)) {
        outcome.kept.push(text);
        // A removal can target a replacement grant even when membership is unchanged.
        const old = before.get(key);
        const current = theirs.get(key);
        if (
          old &&
          current &&
          (old.grantedAt !== current.grantedAt || old.grantedBy !== current.grantedBy)
        ) {
          outcome.overwrites.push(text);
        }
      }
    }
    const changed = changesBetween(next, fresh.value.allowances);
    setDraft(changed ? { items: next, base: fresh } : null);
    // If the other admin made the same edit, Save and Retry both disappear.
    if (!changed) focusHeading(headingId);
    setReloaded(outcome);
  }

  async function save(mine = active): Promise<boolean> {
    // A set whose re-read failed is saved only once it is read again: its tag is stale.
    if (!mine || mine.items.length > TV_ACCESS_MAX_ALLOWANCES || reloadError) return false;
    return (
      (await run(async () => {
        setError("");
        setReloaded(null);
        try {
          const saved = await replaceAdminTvAccess(
            mine.base,
            mine.items.map((i) => i.target),
          );
          adopt(saved);
          setDraft(null);
          setUnsaved(false);
          toast.success(t("web.admin.tv.access.card.saved"));
          return true;
        } catch (err) {
          setUnsaved(true);
          if (isTvEditConflict(err)) {
            await reconcile(mine);
          } else {
            // A refused target is named by its place in what was sent.
            const refused = Object.entries(tvFieldErrors(err)).find(([key]) =>
              key.startsWith("allowances["),
            );
            const place = refused ? Number(/\[(\d+)\]/.exec(refused[0])?.[1]) : -1;
            const item = place >= 0 ? mine.items[place] : undefined;
            setError(
              item && refused
                ? t("web.admin.tv.access.card.refused", {
                    target: describe(item.target, item.names),
                    reason: refused[1],
                  })
                : readableErrorText(err, t("web.admin.tv.access.card.saveFailed")),
            );
          }
          return false;
        }
      })) ?? false
    );
  }

  // The account page may invoke the guard after more edits, even when the
  // number of changed fields stayed the same.
  const latest = useRef({ save, discard });
  useLayoutEffect(() => {
    latest.current = { save, discard };
  });
  useEffect(() => {
    onDirtyChange?.(dirty);
  }, [dirty, onDirtyChange]);
  useEffect(() => {
    if (dirty) {
      begin({
        id: CARD_ID,
        changeCount: changes,
        save: () => latest.current.save(),
        discard: () => latest.current.discard(),
      });
    } else end(CARD_ID);
  }, [begin, end, dirty, changes]);
  useEffect(() => () => end(CARD_ID), [end]);

  const Heading = headingLevel === 2 ? "h2" : "h3";
  const locked = saving || otherCardEditing;
  const child = base?.value.subject.kind === "profile" && base.value.subject.child === true;
  const reachesAll = items.some((item) => item.target.kind === "all");

  const title = t("web.admin.tv.access.card.title", { label: t("web.tv.title") });
  // An account's card is one of its Access & limits cards, and looks it.
  const shell = (body: ReactNode) =>
    subject.kind === "user" ? (
      <DetailCard
        title={title}
        description={description}
        headingId={headingId}
        className={TOUCH_TARGETS}
      >
        <div className="space-y-3 px-4 py-3.5 sm:px-5">{body}</div>
      </DetailCard>
    ) : (
      <section
        aria-labelledby={headingId}
        className={cn(
          "space-y-3",
          subject.kind !== "profile" && "surface-panel rounded-2xl border-0 p-5",
          TOUCH_TARGETS,
        )}
      >
        {subject.kind === "profile" ? (
          <p id={headingId} className="text-muted-foreground text-sm">
            {child ? t("web.admin.tv.access.card.childOnly") : description}
          </p>
        ) : (
          <div className="space-y-1">
            <Heading id={headingId} className="text-base font-semibold">
              {title}
            </Heading>
            <p className="text-muted-foreground text-sm">{description}</p>
          </div>
        )}
        {body}
      </section>
    );
  return shell(
    <>
      {read.isLoading ? (
        <Skeleton className="h-16 w-full" />
      ) : !base ? (
        <div role="alert" className="space-y-2 text-sm">
          <p className="wrap-anywhere">
            {readableErrorText(read.error, t("web.admin.tv.access.card.loadFailed"))}
          </p>
          <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : (
        <>
          {read.isRefetchError ? (
            // A read again that failed (the subject deleted elsewhere, say)
            // keeps what was shown, and says it may be out of date.
            <div role="alert" className="space-y-2 text-sm">
              <p className="wrap-anywhere">
                {readableErrorText(read.error, t("web.admin.tv.access.card.loadFailed"))}
              </p>
              <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
                {t("common.tryAgain")}
              </Button>
            </div>
          ) : null}
          {!child && (read.data ?? base).value.mode === "everyone" ? (
            <EveryoneNotice messageKey={subject.kind === "profile" ? "profile" : "card"} />
          ) : null}
          {group ? (
            <>
              <GroupAllowances group={group} />
              <h4 className="pt-1 text-xs font-medium">{t("web.admin.tv.access.card.own")}</h4>
            </>
          ) : null}
          {items.length === 0 ? (
            <p className="text-muted-foreground text-sm">{t("web.admin.tv.access.card.none")}</p>
          ) : (
            <ul className="divide-y rounded-lg border">
              {items.map((item) => {
                const text = describe(item.target, item.names);
                return (
                  <li
                    key={accessTargetKey(item.target)}
                    className="flex min-h-11 items-center gap-3 px-3 py-1.5"
                  >
                    <span dir="auto" className="min-w-0 flex-1 text-sm wrap-anywhere">
                      {text}
                    </span>
                    <ChannelsHeld channels={item.channels} />
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      aria-label={t("web.admin.tv.access.card.remove", { target: text })}
                      disabled={locked}
                      onClick={() =>
                        edit(
                          items.filter(
                            (i) => accessTargetKey(i.target) !== accessTargetKey(item.target),
                          ),
                        )
                      }
                    >
                      <X className="size-4" aria-hidden="true" />
                    </Button>
                  </li>
                );
              })}
            </ul>
          )}
          {reachesAll && items.length > 1 && subject.kind !== "profile" ? (
            <p className="text-muted-foreground text-xs">
              {t("web.admin.tv.access.card.redundant")}
            </p>
          ) : null}
          <AddAllowance
            taken={new Set(items.map((i) => accessTargetKey(i.target)))}
            full={items.length >= TV_ACCESS_MAX_ALLOWANCES}
            disabled={locked}
            collectionsOnly={child}
            onAdd={(item) => edit([...items, item])}
          />
          <ReloadNotice outcome={reloaded} />
          {reloadError && active ? (
            <div role="alert" className="space-y-2 text-sm">
              <p className="text-destructive">{reloadError}</p>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={saving}
                onClick={() => void run(() => reconcile(active))}
              >
                {t("common.tryAgain")}
              </Button>
            </div>
          ) : null}
          {error ? (
            <p role="alert" className="text-destructive text-sm wrap-anywhere">
              {error}
            </p>
          ) : null}
          {overCap ? (
            <p role="status" className="text-destructive text-sm">
              {t("web.admin.tv.access.card.overCap", {
                count: items.length - TV_ACCESS_MAX_ALLOWANCES,
                count_text: numberText(items.length - TV_ACCESS_MAX_ALLOWANCES),
                max_text: numberText(TV_ACCESS_MAX_ALLOWANCES),
              })}
            </p>
          ) : null}
          {dirty && unsaved ? (
            <div className="flex flex-wrap gap-2">
              {/* Both buttons go once there is nothing to save: focus moves to
                  the card's heading rather than drop to the page. */}
              <Button
                type="button"
                onClick={() => void save().then((saved) => saved && focusHeading(headingId))}
                disabled={saving || reloadError !== "" || overCap}
              >
                {t("web.admin.tv.access.card.save")}
              </Button>
              <Button
                type="button"
                variant="outline"
                disabled={saving}
                onClick={() => {
                  discard();
                  focusHeading(headingId);
                }}
              >
                {t("web.admin.tv.access.card.discard")}
              </Button>
            </div>
          ) : null}
        </>
      )}
    </>,
  );
}

/** What an account has through its access group: read here, changed on the group's page. */
function GroupAllowances({ group }: { group: { id: string; name: string } }) {
  const t = useT();
  const describe = useTargetText();
  const read = useAdminTvAccess({ kind: "group", groupId: group.id });
  const headingId = useId();
  return (
    <section aria-labelledby={headingId} className="space-y-2">
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
        <h4 id={headingId} className="min-w-0 text-xs font-medium wrap-anywhere">
          {t("web.admin.tv.access.card.fromGroup", { group: group.name })}
        </h4>
        <Link
          to={`/admin/access-groups/${encodeURIComponent(group.id)}`}
          className="text-muted-foreground hover:text-foreground text-xs underline"
        >
          {t("web.admin.tv.access.card.editGroup")}
        </Link>
      </div>
      {read.isLoading ? (
        <Skeleton className="h-11 w-full" />
      ) : !read.data ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          <span className="wrap-anywhere">
            {readableErrorText(read.error, t("web.admin.tv.access.card.loadFailed"))}
          </span>
          <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : read.data.value.allowances.length === 0 ? (
        <p className="text-muted-foreground text-sm">{t("web.admin.tv.access.card.none")}</p>
      ) : (
        <ul className="bg-muted/30 divide-y rounded-lg border">
          {itemsOf(read.data.value).map((item) => (
            <li
              key={accessTargetKey(item.target)}
              className="flex min-h-11 items-center gap-3 px-3 py-1.5"
            >
              <span dir="auto" className="min-w-0 flex-1 text-sm wrap-anywhere">
                {describe(item.target, item.names)}
              </span>
              <ChannelsHeld channels={item.channels} />
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

/** How many enabled channels an allowance holds; nothing for one not read yet. */
function ChannelsHeld({ channels }: { channels: number | undefined }) {
  const t = useT();
  if (channels === undefined) return null;
  return (
    <span className="text-muted-foreground max-w-[45%] text-end text-xs wrap-anywhere">
      {channels === 0
        ? t("web.admin.tv.access.card.noChannels")
        : t("web.admin.tv.access.card.channels", {
            count: channels,
            count_text: numberText(channels),
          })}
    </span>
  );
}

/**
 * Picks one target: every channel, a live source, a group of a live source,
 * or a collection. Sources and collections are bounded lists; a source's
 * groups are searched on the server a page at a time. No channel is read. A
 * child profile is offered collections only: nothing else reaches a channel
 * for it.
 */
function AddAllowance({
  taken,
  full,
  disabled,
  collectionsOnly,
  onAdd,
}: {
  taken: ReadonlySet<string>;
  full: boolean;
  disabled: boolean;
  collectionsOnly: boolean;
  onAdd: (item: DraftItem) => void;
}) {
  const t = useT();
  const kindId = useId();
  const [chosenKind, setKind] = useState<AdminTvAccessTargetKind>("source");
  const kind = collectionsOnly ? "collection" : chosenKind;
  const [source, setSource] = useState<PickerOption | null>(null);
  const [group, setGroup] = useState<PickerOption | null>(null);
  const [collection, setCollection] = useState<PickerOption | null>(null);

  let target: AdminTvAccessTarget | null = null;
  if (kind === "all") target = { kind };
  else if (kind === "source" && source) target = { kind, source_id: source.id };
  else if (kind === "source_group" && source && group)
    target = { kind, source_id: source.id, group: group.id };
  else if (kind === "collection" && collection) target = { kind, collection_id: collection.id };
  const already = target !== null && taken.has(accessTargetKey(target));

  return (
    <div className="flex flex-wrap items-end gap-2">
      {!collectionsOnly && (
        <div className="max-w-full space-y-1">
          <label htmlFor={kindId} className="block text-xs font-medium">
            {t("web.admin.tv.access.card.kind")}
          </label>
          <Select
            value={kind}
            disabled={disabled}
            onValueChange={(next) => setKind(next as AdminTvAccessTargetKind)}
          >
            <SelectTrigger id={kindId} className="w-56 max-w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent className={TOUCH_TARGETS}>
              {TARGET_KINDS.map((k) => (
                <SelectItem key={k} value={k}>
                  {t(`web.admin.tv.access.kind.${k}`)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      )}
      {kind === "source" || kind === "source_group" ? (
        <SourcePicker
          value={source}
          disabled={disabled}
          onChange={(next) => {
            setSource(next);
            setGroup(null);
          }}
        />
      ) : null}
      {kind === "source_group" && source ? (
        <SourceGroupPicker
          key={source.id}
          sourceId={source.id}
          value={group}
          onChange={setGroup}
          disabled={disabled}
        />
      ) : null}
      {kind === "collection" ? (
        <CollectionPicker value={collection} onChange={setCollection} disabled={disabled} />
      ) : null}
      <Button
        type="button"
        variant="outline"
        disabled={disabled || full || !target || already}
        onClick={() => {
          if (!target) return;
          onAdd({
            target,
            names: { source: source?.label, collection: collection?.label },
          });
          setGroup(null);
          setCollection(null);
        }}
      >
        {already ? t("web.admin.tv.access.card.already") : t("web.admin.tv.access.card.add")}
      </Button>
      {full ? (
        <p className="text-muted-foreground w-full text-xs">
          {t("web.admin.tv.access.card.full", {
            count: TV_ACCESS_MAX_ALLOWANCES,
            count_text: numberText(TV_ACCESS_MAX_ALLOWANCES),
          })}
        </p>
      ) : null}
    </div>
  );
}
