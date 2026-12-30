import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  hashKey,
  useQueryClient,
  type QueryClient,
  type QueryFilters,
} from "@tanstack/react-query";
import { toast } from "sonner";
import { serverText, t } from "@/i18n";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { sectionKeys } from "@/hooks/queries/keys";
import {
  profileSectionSettingsKey,
  replaceProfileSectionOverrides,
  resetProfileSectionOverrides,
  saveProfileSectionUpdates,
  type ProfileSectionUpdates,
  useProfileSectionOverrides,
  useProfileSectionSettings,
} from "@/hooks/queries/sections";
import { HOME_PAGE, samePage } from "@/lib/homeRows/pages";
import { nextAppendPosition } from "@/lib/homeRows/payloads";
import {
  applySectionDeletion,
  buildSectionOverrides,
  canMutateSectionSettings,
  createOverrideIdSource,
  hydrateRemovedSystemSections,
  sectionSaveErrorMessage,
  type RemovedSystemOverride,
} from "@/lib/homeRows/profileOverrides";
import { stableJson } from "@/lib/homeRows/stableJson";
import type { PageRef } from "@/lib/homeRows/types";
import { V2ProblemError } from "@/api/v2/request";
import { bumpHomeRefreshSignal, invalidateHomeRowCatalogQueries } from "@/pages/homeSurfaceRefresh";

/** One page as the profile edits it: its rows in order and the server rows it removed. */
interface PageState {
  sections: SettingsSectionEntry[];
  removed: RemovedSystemOverride[];
  /** The rows that lost the hero banner to another row in this draft. */
  displacedHeroes?: readonly string[];
}

/** `profile` is the household profile that made the change; only it is written. */
type QueueEntry = { page: PageRef; profile: ProfileRequestContextSnapshot } & (
  | {
      kind: "save";
      state: PageState;
      /** The page as read when the draft was started, which the save compares it to. */
      baseline: SettingsSectionEntry[];
      changedIds: Set<string>;
      /** The row this save unlocks. Edits wait for it, so no later change merges into it. */
      unlocked?: string;
    }
  | { kind: "reset" }
);

/** The updates switch, waiting for the saves before it. */
interface UpdatesChange {
  enabled: boolean;
  profile: ProfileRequestContextSnapshot;
  /** The message once it is saved. */
  done: string;
}

interface SaveQueue {
  running: boolean;
  /** The newest state not yet sent; a later change replaces it. */
  next: QueueEntry | null;
  /** Sent once no save is left. */
  updates: UpdatesChange | null;
}

/** A server row changed since the queue was last idle, to tell whether that locked or unlocked it. */
interface TouchedRow {
  /** The row before the first of these changes. */
  before: SettingsSectionEntry;
  /** The hero it replaced, if any. */
  replacedHero?: string;
  /** Unlocked from its menu. */
  unlocked?: boolean;
}

const NO_SECTIONS: SettingsSectionEntry[] = [];

function idList(ids: string | readonly string[]): readonly string[] {
  return typeof ids === "string" ? [ids] : ids;
}

/** Whether a row still reads as `other`: nobody changed it since. */
function sameContent(a: SettingsSectionEntry, b: SettingsSectionEntry): boolean {
  const content = ({ title, hidden, featured, item_limit, config }: SettingsSectionEntry) =>
    stableJson({ title, hidden, featured, item_limit, config: config ?? {} });
  return content(a) === content(b);
}

/** A locked row as unlocking leaves it, until the page is read again. */
function unlockedRow(row: SettingsSectionEntry): SettingsSectionEntry {
  const { server_version: server, ...rest } = row;
  return {
    ...rest,
    ...(server && {
      ...server,
      title_key: server.title_key,
      title_args: server.title_args,
      config: server.config,
    }),
    hidden: false,
    locked: false,
  };
}

/**
 * Reads the pages again after a save, an open Home or library page included.
 * What waits while updates are off is read again only if the save may have
 * failed: a save doesn't change the switch, the server compares every page for
 * that answer, and turning updates on asks for it anew.
 */
async function refreshRows(queryClient: QueryClient, landed: boolean) {
  const updates = hashKey(sectionKeys.profileUpdates());
  const filters: QueryFilters = {
    queryKey: sectionKeys.all,
    predicate: ({ queryKey }) => !landed || hashKey(queryKey) !== updates,
  };
  // An answer from before the save must not land after it and count as fresh.
  await queryClient.cancelQueries(filters);
  await queryClient.invalidateQueries(filters);
  // An open page loads its rows' titles itself, and its layout may read the
  // same as before.
  bumpHomeRefreshSignal(queryClient);
}

const lockToastId = (rowId: string) => `row-lock:${rowId}`;

function pageQuery(page: PageRef) {
  return {
    scope: page.kind,
    libraryId: page.kind === "library" ? page.libraryId : undefined,
    libraryKey: page.kind === "library" ? String(page.libraryId) : undefined,
  };
}

export interface ProfileHomeRows {
  page: PageRef;
  /** Returns false, and stays on this page, while this page still has saves to send. */
  setPage(ref: PageRef): boolean;
  scope: "home" | "library";
  libraryId: number | undefined;
  /** The page's rows in order, including changes not saved yet. */
  sections: SettingsSectionEntry[];
  /** The page's rows as last read, without changes not saved yet. */
  savedSections: SettingsSectionEntry[];
  /** Both the rows and the saved overrides have loaded. */
  ready: boolean;
  /** The rows are still loading for the first time. */
  loading: boolean;
  /** Why the rows failed to load, when they did and none are on screen. */
  loadError: Error | null;
  /** Reads the rows and the saved overrides again. */
  reload(): Promise<void>;
  /** Changes save only when the page is ready and no reset is in flight. */
  canEdit: boolean;
  /** The saved overrides failed to load, so editing stays off. */
  overridesFailed: boolean;
  /** A save or reset, or the refetch after it, is still in flight. */
  pending: boolean;
  setHidden(id: string, hidden: boolean): void;
  /**
   * Moves `activeId` to where `orderedIds` (the order the user saw, after the
   * move) puts it: before the next row there still on the page, else after
   * the one before it. Rows that came or went since then don't shift it.
   */
  move(activeId: string, orderedIds: readonly string[]): void;
  /**
   * Replaces the row with the same id, or adds it at the bottom. A page has
   * one hero banner, so saving a featured row makes the hero before it a
   * regular row in the same save.
   */
  saveSection(section: SettingsSectionEntry): void;
  /** Removes server rows from this page and deletes the profile's own rows, in one save. */
  remove(ids: string | readonly string[]): void;
  /** Drops every override this profile saved for the page. */
  reset(): void;
  /** Drops the profile's changes to a locked row, which keeps its place. */
  unlock(id: string): void;
  /**
   * Turns the server's updates on or off for every page, after the saves before
   * it. Ignored while an earlier turn is still on its way.
   */
  setUpdates(enabled: boolean, done: string): void;
  /** What the updates switch is being set to, until the pages are read again. */
  updatesTarget: boolean | null;
  /** Resolves once no save is in flight or waiting. */
  whenIdle(): Promise<void>;
  /** When this tab last saved a change to the row, in ms since the epoch. */
  lastWriteAt(rowId: string): number | undefined;
}

/**
 * Settings > Home Screen: one page's rows for this profile, and every write to
 * them. A save replaces the saved overrides of the rows it lists (the rows the
 * page showed and the ones the draft touched) and keeps every other saved one.
 * The server checks no version, so saves go out one at a time: changes made while one is in flight
 * merge into a single next save that carries every row they touched, and the
 * newest state wins, naming the rows of the saves before it. A failed save
 * puts the last saved state back unless a newer change is still to be sent,
 * and edits then wait for the refetch, since the save may have landed. A
 * change is written only as the profile that made it: one still queued when
 * another profile is picked is dropped, and that profile's first change starts
 * from its own rows. The page can't be switched until its saves and the
 * refetch after them land.
 *
 * The server decides which rows a save locks, so whether one locked or unlocked
 * a row is read from the page after it. A message then says so; the Undo on it
 * unlocks the row again, unless the row, the page or the profile changed since.
 */
export function useProfileHomeRows(): ProfileHomeRows {
  const queryClient = useQueryClient();
  const [page, setPageState] = useState<PageRef>(HOME_PAGE);
  const { scope, libraryId } = pageQuery(page);
  const settingsQuery = useProfileSectionSettings(scope, libraryId);
  const rawOverridesQuery = useProfileSectionOverrides(scope, libraryId);

  const [draft, setDraftState] = useState<PageState | null>(null);
  // Mirrors `draft` so changes made in one event build on each other.
  const draftRef = useRef<PageState | null>(null);
  // The profile whose changes the draft holds; another profile's change starts over.
  const draftProfile = useRef<ProfileRequestContextSnapshot | null>(null);
  // The page as read when the draft was started. A refetch between saves may
  // bring an admin's edit; comparing the draft to it would pin the old value.
  const draftBaseline = useRef<SettingsSectionEntry[]>(NO_SECTIONS);
  const [pending, setPending] = useState(false);
  // Edits wait for the read after a reset or a failed save: until then they
  // would be built on rows and overrides the server may already have changed.
  const [editsHeld, setEditsHeld] = useState(false);
  const queue = useRef<SaveQueue>({ running: false, next: null, updates: null });
  const idle = useRef<Promise<void>>(Promise.resolve());
  const [updatesChange, setUpdatesChange] = useState<UpdatesChange | null>(null);
  const touched = useRef(new Map<string, TouchedRow>());
  // Rows whose lock message, with its Undo, may still be up.
  const lockToasts = useRef(new Set<string>());
  // New override IDs for admin rows on this page, reused until the page changes.
  const newOverrideId = useRef(createOverrideIdSource());
  const writes = useRef(new Map<string, number>());

  const ready = canMutateSectionSettings(settingsQuery, rawOverridesQuery);
  const canEdit = ready && !editsHeld;

  const setDraft = useCallback((next: PageState | null) => {
    draftRef.current = next;
    setDraftState(next);
  }, []);

  const serverSections = settingsQuery.data?.sections;
  const savedOverrides = rawOverridesQuery.data?.overrides;
  const sections = useMemo(() => draft?.sections ?? serverSections ?? [], [draft, serverSections]);

  const send = useCallback(
    async (entry: QueueEntry) => {
      const { scope, libraryKey } = pageQuery(entry.page);
      if (entry.kind === "reset") {
        await resetProfileSectionOverrides({
          scope,
          libraryId: libraryKey,
          profileContext: entry.profile,
        });
        return;
      }
      // The rows this save covers: the page the draft started from plus every
      // row it touched, so a row it created and deleted is dropped too. The
      // server keeps the saved override of every other row, such as an admin
      // row that is off or a row of a library this profile cannot see.
      const listed = new Set([...entry.baseline.map((s) => s.id), ...entry.changedIds]);
      // Built when sent, against the overrides as last read, so it keeps the
      // override IDs the save before it stored; and against the page the draft
      // started from, so it stores only what this profile changed.
      const overrides = buildSectionOverrides(entry.state.sections, entry.state.removed, {
        savedOverrides: queryClient.getQueryData<{ overrides: SectionOverride[] }>(
          sectionKeys.profileOverridesRaw(scope, libraryKey),
        )?.overrides,
        baseline: entry.baseline,
        newId: newOverrideId.current,
        listed,
        unlocked: entry.unlocked,
        displacedHeroes: entry.state.displacedHeroes,
      });
      await replaceProfileSectionOverrides({
        scope,
        library_id: libraryKey,
        overrides,
        listed_ids: [...listed],
        profileContext: entry.profile,
      });
      const now = Date.now();
      for (const id of entry.changedIds) writes.current.set(id, now);
    },
    [queryClient],
  );

  const sendUpdates = useCallback(
    async ({ enabled, profile, done }: UpdatesChange) => {
      if (!isCapturedProfileAuthorityActive(profile)) return;
      let landed = false;
      try {
        const saved = await saveProfileSectionUpdates(enabled, profile);
        if (!isCapturedProfileAuthorityActive(profile)) return;
        await queryClient.cancelQueries({ queryKey: sectionKeys.profileUpdates() });
        queryClient.setQueryData<ProfileSectionUpdates>(sectionKeys.profileUpdates(), saved);
        landed = true;
        toast.success(done);
      } catch (error) {
        if (isCapturedProfileAuthorityActive(profile)) {
          setUpdatesChange(null);
          toast.error(
            error instanceof V2ProblemError && error.status === 409
              ? t("web.home.updates.tooLarge")
              : t("web.home.updates.saveFailed"),
          );
        }
      }
      // It covers Home and every library page. A failed one may still have landed.
      void invalidateHomeRowCatalogQueries(queryClient);
      void queryClient.invalidateQueries({ queryKey: ["home-row-peek"] });
      await refreshRows(queryClient, landed);
    },
    [queryClient],
  );

  const dismissLockToast = useCallback((rowId: string) => {
    if (lockToasts.current.delete(rowId)) toast.dismiss(lockToastId(rowId));
  }, []);
  const dismissLockToasts = useCallback(() => {
    for (const rowId of [...lockToasts.current]) dismissLockToast(rowId);
  }, [dismissLockToast]);
  // A message outlasts the page; its Undo must not.
  const onPage = useRef(false);
  useEffect(() => {
    onPage.current = true;
    return () => {
      onPage.current = false;
      dismissLockToasts();
    };
  }, [dismissLockToasts]);

  // Undo on a lock message, as the latest render does it.
  const undoLock = useRef<(landed: SettingsSectionEntry, was: TouchedRow) => boolean>(() => false);

  /** Says which of the rows changed since the last call are locked or unlocked now. */
  const announceLocks = useCallback(() => {
    const changes = [...touched.current];
    touched.current.clear();
    const profile = draftProfile.current;
    if (changes.length === 0 || !profile || !isCapturedProfileAuthorityActive(profile)) return;
    const landed = queryClient.getQueryData<{ sections: SettingsSectionEntry[] }>(
      profileSectionSettingsKey(scope, libraryId),
    )?.sections;
    const updates = queryClient.getQueryData<ProfileSectionUpdates>(sectionKeys.profileUpdates());
    for (const [id, was] of changes) {
      const now = landed?.find((s) => s.id === id);
      if (!now || Boolean(now.locked) === Boolean(was.before.locked)) continue;
      const row = serverText(now.title_key, now.title_args, now.title);
      if (!now.locked) {
        toast.success(
          was.unlocked
            ? t("web.home.rowLock.serverToast", { row })
            : updates?.enabled === false
              ? t("web.home.rowLock.unlockedToastOff", { row })
              : t("web.home.rowLock.unlockedToast", { row }),
        );
        continue;
      }
      const locked = t("web.home.rowLock.lockedToast", { row });
      if (!onPage.current) {
        toast.success(locked);
        continue;
      }
      lockToasts.current.add(id);
      toast.success(locked, {
        id: lockToastId(id),
        action: {
          label: t("web.home.rowLock.undo"),
          onClick: () => {
            const current = lockToasts.current.delete(id);
            if (
              !current ||
              !isCapturedProfileAuthorityActive(profile) ||
              !undoLock.current(now, was)
            )
              toast.error(t("web.home.rows.draft.saveFailed"));
          },
        },
      });
    }
  }, [libraryId, queryClient, scope]);

  const runQueue = useCallback(async () => {
    const q = queue.current;
    while (q.next || q.updates) {
      if (!q.next) {
        await sendUpdates(q.updates!);
        q.updates = null;
        continue;
      }
      const entry = q.next;
      q.next = null;
      // The cached overrides it builds on now belong to the other profile.
      if (!isCapturedProfileAuthorityActive(entry.profile)) continue;
      let failed = false;
      try {
        await send(entry);
        if (entry.kind === "reset") toast.success(t("web.common.toast.homeRows.reset"));
      } catch (error) {
        failed = true;
        if (entry.kind === "reset") {
          toast.error(t("web.common.toast.homeRows.resetFailed"));
        } else {
          toast.error(sectionSaveErrorMessage(error));
          // With no newer change to send, show the last saved state again. A
          // failed save may still have landed, so edits wait for the refetch.
          // Read through the ref: a newer change may have arrived during the await.
          if (!queue.current.next) {
            setDraft(null);
            setEditsHeld(true);
          }
        }
      }
      // A failed save may still have landed, so refetch after every attempt.
      if (entry.page.kind === "home") void invalidateHomeRowCatalogQueries(queryClient);
      await refreshRows(queryClient, !failed);
      // A newer change by the same profile carries the user's latest state,
      // this save's edits included, so it names this save's rows too: the
      // overrides it builds on may not hold them yet if the save failed or
      // the refetch did. Read through the ref, as above.
      const newer = queue.current.next;
      if (
        entry.kind === "save" &&
        newer?.kind === "save" &&
        newer.profile.profileId === entry.profile.profileId
      ) {
        for (const id of entry.changedIds) newer.changedIds.add(id);
      }
    }
    q.running = false;
    setDraft(null);
    setEditsHeld(false);
    setUpdatesChange(null);
    setPending(false);
    announceLocks();
  }, [announceLocks, queryClient, send, sendUpdates, setDraft]);

  const drain = useCallback(() => {
    if (queue.current.running) return;
    queue.current.running = true;
    setPending(true);
    idle.current = runQueue();
  }, [runQueue]);
  const whenIdle = useCallback(() => idle.current, []);

  const change = useCallback(
    (
      ids: string | readonly string[],
      edit: (state: PageState) => PageState | null,
      unlocks?: "unlock" | "undo",
    ): boolean => {
      if (!canEdit) return false;
      const profile = captureProfileRequestContext();
      if (!profile) return false;
      const current =
        draftProfile.current && isCapturedProfileAuthorityActive(draftProfile.current)
          ? draftRef.current
          : null;
      const baseline = current ? draftBaseline.current : (serverSections ?? []);
      const base = current ?? {
        sections: baseline,
        removed: hydrateRemovedSystemSections(savedOverrides),
      };
      const next = edit(base);
      if (!next) return false;
      // Another profile's rows are not this one's to report on.
      if (draftProfile.current && draftProfile.current.profileId !== profile.profileId)
        touched.current.clear();
      const [changedId, ...others] = idList(ids);
      const before = base.sections.find((s) => s.id === changedId);
      if (before && !before.is_custom && next.sections.some((s) => s.id === changedId)) {
        const earlier = touched.current.get(before.id);
        touched.current.set(before.id, {
          before: earlier?.before ?? before,
          replacedHero: earlier?.replacedHero ?? others[0],
          unlocked: unlocks === "unlock",
        });
      }
      setDraft(next);
      draftProfile.current = profile;
      draftBaseline.current = baseline;
      const q = queue.current;
      // A queued save by another profile is dropped, and its rows with it.
      const queued =
        q.next?.kind === "save" && q.next.profile.profileId === profile.profileId
          ? q.next.changedIds
          : [];
      const changedIds = new Set(queued);
      for (const id of idList(ids)) changedIds.add(id);
      const unlocked = unlocks && changedId;
      q.next = { kind: "save", page, profile, state: next, baseline, changedIds, unlocked };
      // A change on top of an unlock would be compared with the row as it was locked.
      if (unlocks) setEditsHeld(true);
      drain();
      return true;
    },
    [canEdit, drain, page, savedOverrides, serverSections, setDraft],
  );

  const setHidden = useCallback(
    (id: string, hidden: boolean) => {
      dismissLockToast(id);
      change(id, (state) => ({
        ...state,
        sections: state.sections.map((s) => (s.id === id ? { ...s, hidden } : s)),
      }));
    },
    [change, dismissLockToast],
  );

  const move = useCallback(
    (activeId: string, orderedIds: readonly string[]) => {
      change(activeId, (state) => {
        const moved = state.sections.find((s) => s.id === activeId);
        const at = orderedIds.indexOf(activeId);
        if (!moved || at === -1) return null;
        const rest = state.sections.filter((s) => s !== moved);
        const indexOf = (id: string) => rest.findIndex((s) => s.id === id);
        const after = orderedIds.slice(at + 1).find((id) => indexOf(id) !== -1);
        const before = orderedIds
          .slice(0, at)
          .reverse()
          .find((id) => indexOf(id) !== -1);
        let to: number;
        if (after !== undefined) to = indexOf(after);
        else if (before !== undefined) to = indexOf(before) + 1;
        else return null;
        const sections = [...rest.slice(0, to), moved, ...rest.slice(to)];
        if (sections.every((s, index) => s === state.sections[index])) return null;
        return { ...state, sections };
      });
    },
    [change],
  );

  const saveSection = useCallback(
    (section: SettingsSectionEntry) => {
      const previousHeroes = section.featured
        ? sections.filter((s) => s.featured && s.id !== section.id).map((s) => s.id)
        : [];
      for (const id of [section.id, ...previousHeroes]) dismissLockToast(id);
      change([section.id, ...previousHeroes], (state) => {
        const others = section.featured
          ? state.sections.map((s) => (s.featured ? { ...s, featured: false } : s))
          : state.sections;
        const lost = section.featured
          ? state.sections.filter((s) => s.featured && s.id !== section.id).map((s) => s.id)
          : [];
        return {
          ...state,
          // A row made the hero again has the profile's own choice from here on.
          displacedHeroes: [
            ...(state.displacedHeroes ?? []).filter((id) => id !== section.id || !section.featured),
            ...lost,
          ],
          sections: others.some((s) => s.id === section.id)
            ? others.map((s) => (s.id === section.id ? section : s))
            : [
                ...others,
                { ...section, position: nextAppendPosition(others.map((s) => s.position)) },
              ],
        };
      });
    },
    [change, dismissLockToast, sections],
  );

  // A removed row is not on the page any more, so naming it changes nothing
  // the save leaves out; it only records the write. Several go in one save:
  // the server refuses a save that still holds any rule row while rule rows
  // are off, so deleting them one save at a time would never get through.
  const remove = useCallback(
    (ids: string | readonly string[]) => {
      for (const id of idList(ids)) dismissLockToast(id);
      change(ids, (state) =>
        idList(ids).reduce<PageState>((current, id) => {
          const next = applySectionDeletion(current.sections, current.removed, id);
          return { ...current, sections: next.sections, removed: next.removedSystemSections };
        }, state),
      );
    },
    [change, dismissLockToast],
  );

  const unlock = useCallback(
    (id: string) => {
      dismissLockToast(id);
      change(
        id,
        (state) =>
          state.sections.some((s) => s.id === id && s.locked)
            ? {
                ...state,
                sections: state.sections.map((s) => (s.id === id ? unlockedRow(s) : s)),
              }
            : null,
        "unlock",
      );
    },
    [change, dismissLockToast],
  );

  // The row followed the server before the change that locked it, so taking the
  // change back is unlocking it, and giving the banner back to the hero before it.
  const undoLockedRow = useCallback(
    (landed: SettingsSectionEntry, { before, replacedHero }: TouchedRow) =>
      change(
        replacedHero ? [landed.id, replacedHero] : landed.id,
        (state) => {
          const row = state.sections.find((s) => s.id === landed.id);
          if (!row || !sameContent(row, landed)) return null;
          const heroBack = row.featured && !before.featured ? replacedHero : undefined;
          return {
            ...state,
            sections: state.sections.map((s) => {
              if (s === row) return { ...before, position: s.position, locked: false };
              return s.id === heroBack ? { ...s, featured: true } : s;
            }),
          };
        },
        "undo",
      ),
    [change],
  );
  useEffect(() => {
    undoLock.current = undoLockedRow;
  }, [undoLockedRow]);

  const setUpdates = useCallback(
    (enabled: boolean, done: string) => {
      const profile = captureProfileRequestContext();
      if (!profile || queue.current.updates) return;
      const next = { enabled, profile, done };
      queue.current.updates = next;
      setUpdatesChange(next);
      // Until the pages are read again, edits would build on rows that may go.
      setEditsHeld(true);
      dismissLockToasts();
      drain();
    },
    [dismissLockToasts, drain],
  );

  const reset = useCallback(() => {
    if (!canEdit) return;
    const profile = captureProfileRequestContext();
    if (!profile) return;
    // Edits wait for the reset: until the page refetches they would be built on
    // the overrides it drops and save them again.
    setEditsHeld(true);
    dismissLockToasts();
    touched.current.clear();
    queue.current.next = { kind: "reset", page, profile };
    drain();
  }, [canEdit, dismissLockToasts, drain, page]);

  const setPage = useCallback(
    (ref: PageRef) => {
      if (queue.current.running) return false;
      if (samePage(ref, page)) return true;
      newOverrideId.current = createOverrideIdSource();
      dismissLockToasts();
      setDraft(null);
      setPageState(ref);
      return true;
    },
    [dismissLockToasts, page, setDraft],
  );

  const lastWriteAt = useCallback((rowId: string) => writes.current.get(rowId), []);

  const { refetch: refetchSettings } = settingsQuery;
  const { refetch: refetchOverrides } = rawOverridesQuery;
  const reload = useCallback(async () => {
    await Promise.all([refetchSettings(), refetchOverrides()]);
  }, [refetchOverrides, refetchSettings]);

  return {
    page,
    setPage,
    scope,
    libraryId,
    sections,
    savedSections: serverSections ?? NO_SECTIONS,
    ready,
    loading: settingsQuery.isLoading,
    loadError: settingsQuery.data ? null : settingsQuery.error,
    reload,
    canEdit,
    overridesFailed: rawOverridesQuery.isError,
    pending,
    setHidden,
    move,
    saveSection,
    remove,
    reset,
    unlock,
    setUpdates,
    updatesTarget:
      updatesChange && isCapturedProfileAuthorityActive(updatesChange.profile)
        ? updatesChange.enabled
        : null,
    whenIdle,
    lastWriteAt,
  };
}
