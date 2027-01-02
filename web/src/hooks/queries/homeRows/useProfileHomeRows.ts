import { useCallback, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { t } from "@/i18n";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { sectionKeys } from "@/hooks/queries/keys";
import {
  replaceProfileSectionOverrides,
  resetProfileSectionOverrides,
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
import type { PageRef } from "@/lib/homeRows/types";

/** One page as the profile edits it: its rows in order and the server rows it removed. */
interface PageState {
  sections: SettingsSectionEntry[];
  removed: RemovedSystemOverride[];
}

/** Told whether a change was saved: false when it failed (with the error), or was dropped unsent. */
type Settled = (saved: boolean, error?: unknown) => void;

/** `profile` is the household profile that made the change; only it is written. */
type QueueEntry = { page: PageRef; profile: ProfileRequestContextSnapshot; settled: Settled[] } & (
  | {
      kind: "save";
      state: PageState;
      /** The page as read when the draft was started, which the save compares it to. */
      baseline: SettingsSectionEntry[];
      changedIds: Set<string>;
    }
  | { kind: "reset" }
);

interface SaveQueue {
  running: boolean;
  /** The newest state not yet sent; a later change replaces it. */
  next: QueueEntry | null;
}

const NO_SECTIONS: SettingsSectionEntry[] = [];

function idList(ids: string | readonly string[]): readonly string[] {
  return typeof ids === "string" ? [ids] : ids;
}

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
  /** settled is told whether the move was saved. */
  move(activeId: string, orderedIds: readonly string[], settled?: (saved: boolean) => void): void;
  /**
   * Replaces the row with the same id, or adds it at the bottom. A page has
   * one hero banner, so saving a featured row makes the hero before it a
   * regular row in the same save.
   */
  saveSection(section: SettingsSectionEntry, settled?: Settled): void;
  /** Removes server rows from this page and deletes the profile's own rows, in one save. */
  remove(ids: string | readonly string[]): void;
  /** Drops every override this profile saved for the page. */
  /** settled is told whether the reset was saved. */
  reset(settled?: (saved: boolean) => void): void;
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
  const queue = useRef<SaveQueue>({ running: false, next: null });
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

  const drain = useCallback(async () => {
    const q = queue.current;
    if (q.running) return;
    q.running = true;
    setPending(true);
    while (q.next) {
      const entry = q.next;
      q.next = null;
      // The cached overrides it builds on now belong to the other profile.
      if (!isCapturedProfileAuthorityActive(entry.profile)) {
        for (const settled of entry.settled) settled(false);
        continue;
      }
      let saved = false;
      let failure: unknown;
      try {
        await send(entry);
        saved = true;
        if (entry.kind === "reset") toast.success(t("web.common.toast.homeRows.reset"));
      } catch (error) {
        failure = error;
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
      await queryClient.invalidateQueries({ queryKey: sectionKeys.all });
      for (const settled of entry.settled) settled(saved, failure);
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
    setPending(false);
  }, [queryClient, send, setDraft]);

  // A change whose save it waits on passes settled: told once, whether it
  // was saved (true too when it changed nothing).
  const change = useCallback(
    (
      ids: string | readonly string[],
      edit: (state: PageState) => PageState | null,
      settled?: Settled,
    ) => {
      if (!canEdit) {
        settled?.(false);
        return;
      }
      const profile = captureProfileRequestContext();
      if (!profile) {
        settled?.(false);
        return;
      }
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
      if (!next) {
        settled?.(true);
        return;
      }
      setDraft(next);
      draftProfile.current = profile;
      draftBaseline.current = baseline;
      const q = queue.current;
      // A queued save by another profile is dropped, and its rows with it.
      const merged = q.next?.kind === "save" && q.next.profile.profileId === profile.profileId;
      const queued = merged && q.next?.kind === "save" ? q.next.changedIds : [];
      const changedIds = new Set(queued);
      for (const id of idList(ids)) changedIds.add(id);
      // This save carries the one it replaces, so that one's waiters are told by it.
      const waiting = merged ? (q.next?.settled ?? []) : [];
      if (!merged) for (const dropped of q.next?.settled ?? []) dropped(false);
      q.next = {
        kind: "save",
        page,
        profile,
        state: next,
        baseline,
        changedIds,
        settled: settled ? [...waiting, settled] : waiting,
      };
      void drain();
    },
    [canEdit, drain, page, savedOverrides, serverSections, setDraft],
  );

  const setHidden = useCallback(
    (id: string, hidden: boolean) =>
      change(id, (state) => ({
        ...state,
        sections: state.sections.map((s) => (s.id === id ? { ...s, hidden } : s)),
      })),
    [change],
  );

  const move = useCallback(
    (activeId: string, orderedIds: readonly string[], settled?: Settled) =>
      change(
        activeId,
        (state) => {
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
        },
        settled,
      ),
    [change],
  );

  const saveSection = useCallback(
    (section: SettingsSectionEntry, settled?: Settled) => {
      const previousHeroes = section.featured
        ? sections.filter((s) => s.featured && s.id !== section.id).map((s) => s.id)
        : [];
      change(
        [section.id, ...previousHeroes],
        (state) => {
          const others = section.featured
            ? state.sections.map((s) => (s.featured ? { ...s, featured: false } : s))
            : state.sections;
          return {
            ...state,
            sections: others.some((s) => s.id === section.id)
              ? others.map((s) => (s.id === section.id ? section : s))
              : [
                  ...others,
                  { ...section, position: nextAppendPosition(others.map((s) => s.position)) },
                ],
          };
        },
        settled,
      );
    },
    [change, sections],
  );

  // A removed row is not on the page any more, so naming it changes nothing
  // the save leaves out; it only records the write. Several go in one save:
  // the server refuses a save that still holds any rule row while rule rows
  // are off, so deleting them one save at a time would never get through.
  const remove = useCallback(
    (ids: string | readonly string[]) =>
      change(ids, (state) =>
        idList(ids).reduce<PageState>((current, id) => {
          const next = applySectionDeletion(current.sections, current.removed, id);
          return { sections: next.sections, removed: next.removedSystemSections };
        }, state),
      ),
    [change],
  );

  const reset = useCallback(
    (settled?: Settled) => {
      if (!canEdit) {
        settled?.(false);
        return;
      }
      const profile = captureProfileRequestContext();
      if (!profile) {
        settled?.(false);
        return;
      }
      // Edits wait for the reset: until the page refetches they would be built on
      // the overrides it drops and save them again. A save still waiting is
      // dropped with them.
      setEditsHeld(true);
      for (const dropped of queue.current.next?.settled ?? []) dropped(false);
      queue.current.next = { kind: "reset", page, profile, settled: settled ? [settled] : [] };
      void drain();
    },
    [canEdit, drain, page],
  );

  const setPage = useCallback(
    (ref: PageRef) => {
      if (queue.current.running) return false;
      if (samePage(ref, page)) return true;
      newOverrideId.current = createOverrideIdSource();
      setDraft(null);
      setPageState(ref);
      return true;
    },
    [page, setDraft],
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
    lastWriteAt,
  };
}
