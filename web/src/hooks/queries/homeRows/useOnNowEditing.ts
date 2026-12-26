/**
 * On Now rows in the Home rows editors. The editors list them among Home's
 * sections, but they are not sections: they are read and written through
 * their own routes, and the section adapter underneath never sees them. These
 * hooks wrap a section adapter so the list's moves, switches, adds and edits
 * go to the right store.
 */
import { useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { replaceTVHomeRows, resetTVHomeRows, type TVHomeRowsRead } from "@/api/v2/tvHomeRows";
import { useLiveTVAvailable, useTVProfileId } from "@/hooks/queries/tv";
import { tvHomeRowsKey, useTVHomeRows } from "@/hooks/queries/tvHomeRows";
import { tvKeys } from "@/hooks/queries/tvKeys";
import { useT, type MessageKey } from "@/i18n";
import { withOnNowKind } from "@/lib/homeRows/catalog";
import {
  fromProfileRow,
  isOnNowRowId,
  onNowHomeRow,
  onNowRowFromDraft,
  onNowRowId,
  placeOnNowRows,
  toProfileWrite,
  withOnNowEditRows,
  type OnNowEditRow,
} from "@/lib/homeRows/onNowEditing";
import type { RowDraft } from "@/lib/homeRows/rowDraft";
import {
  RowChangedError,
  type EditSession,
  type HomeRow,
  type HomeRowsAdapter,
  type Surface,
} from "@/lib/homeRows/types";
import type { RecipeCatalogResponse } from "@/lib/recipes";
import { TV_ON_NOW_TYPE } from "@/lib/sectionTypes";
import type { ProfileHomeRowsAdapter } from "./useProfileHomeRowsAdapter";

/** A surface's On Now rows as read, and what a change to them is sent over. */
export interface OnNowRead<Validator> {
  rows: OnNowEditRow[];
  validator: Validator;
}

/** Where one surface's On Now rows are read and written. */
export interface OnNowStore<Validator> {
  /** Undefined while they load, and off Home or while the surface has none to offer. */
  read: OnNowRead<Validator> | undefined;
  /** The rows as the cache holds them now, which `read` follows a render later. */
  cached(): OnNowRead<Validator> | undefined;
  /** A new row may be an On Now row. */
  offered: boolean;
  /**
   * Replaces the rows whole over the ones `validator` names, and answers the
   * validator of what it wrote. The cache holds the server's rows when it is
   * done, saved or not.
   */
  save(rows: OnNowEditRow[], validator: Validator): Promise<Validator>;
  failedText: MessageKey;
  /**
   * Moves one section and answers whether that was saved; without it, a move
   * is the section adapter's reorder alone.
   */
  reorderSections?(sectionIds: string[], movedId: string): Promise<boolean>;
  /** Told when a move saved the On Now rows but not the sections. */
  sectionsNotMoved?(): void;
}

export interface OnNowEditing {
  /** The catalog of kinds for a new row: with the On Now kind when it is offered. */
  catalog(catalog: RecipeCatalogResponse | undefined): RecipeCatalogResponse | undefined;
  /** Whether the row is an On Now row. */
  isOnNow(id: string): boolean;
  /** Whether Edit row opens it: a profile edits only its own On Now rows. */
  editable(id: string): boolean;
}

const NO_ROWS: OnNowEditRow[] = [];
const SAVE_FAILED_TOAST = "on-now-rows-save-failed";

export function useOnNowEditor<A extends HomeRowsAdapter, Validator>(
  base: A,
  store: OnNowStore<Validator>,
) {
  const t = useT();
  const surface: Surface = base.surface;
  const [draft, setDraft] = useState<OnNowEditRow[] | null>(null);
  const [writing, setWriting] = useState(0);
  const { read, cached, save, failedText } = store;
  const rows = draft ?? read?.rows ?? NO_ROWS;
  // Each change builds on the rows as the last change left them, not as the
  // last render had them: the rows on their way while a write is, else the
  // rows as last saved or read. A write that failed leaves nothing of itself.
  const latest = useRef(rows);
  // What the next write is sent over: the validator the rows in `latest` were
  // read with, or the one the write before it is about to answer.
  const over = useRef<Promise<Validator> | undefined>(undefined);
  const inFlight = useRef(0);
  const settle = useCallback((now: OnNowRead<Validator> | undefined) => {
    latest.current = now?.rows ?? NO_ROWS;
    over.current = now && Promise.resolve(now.validator);
  }, []);
  useLayoutEffect(() => {
    if (inFlight.current === 0) settle(read);
  }, [read, settle]);

  /**
   * Saves the rows whole and answers them as saved; a failure is said in a
   * toast unless `quiet` (the caller reports it). Changes made while a write
   * is on its way were built on its rows: when it fails they fail with it, and
   * nothing of them is sent over rows they never saw.
   */
  const write = useCallback(
    async (next: OnNowEditRow[], options?: { quiet?: boolean }) => {
      latest.current = next;
      setDraft(next);
      inFlight.current++;
      setWriting(inFlight.current);
      const run = (over.current ?? Promise.reject(new RowChangedError())).then((validator) =>
        save(next, validator),
      );
      over.current = run;
      try {
        await run;
        return cached()?.rows ?? next;
      } catch (error) {
        // Said once for a write and the changes that failed with it.
        if (!options?.quiet)
          toast.error(error instanceof Error && error.message ? error.message : t(failedText), {
            id: SAVE_FAILED_TOAST,
          });
        throw error;
      } finally {
        inFlight.current--;
        setWriting(inFlight.current);
        // Once nothing is on its way: the rows as the server has them.
        if (inFlight.current === 0) {
          settle(cached());
          setDraft(null);
        }
      }
    },
    [cached, failedText, save, settle, t],
  );

  const find = useCallback(
    (id: string) => latest.current.find((row) => onNowRowId(row) === id),
    [],
  );
  // A profile changes what its own rows show, never the administrator's.
  const editable = useCallback((row: OnNowEditRow) => surface === "admin" || row.own, [surface]);

  const change = useCallback(
    (id: string, update: (row: OnNowEditRow) => OnNowEditRow) =>
      write(latest.current.map((row) => (onNowRowId(row) === id ? update(row) : row))),
    [write],
  );

  const mergedRows = useMemo(() => withOnNowEditRows(base.rows, rows), [base.rows, rows]);

  const reorder = useCallback(
    async (orderedIds: string[], orderToken?: unknown, movedId?: string) => {
      const sectionIds = orderedIds.filter((id) => !isOnNowRowId(id));
      const sectionsMoved = sectionIds.some((id, index) => base.rows[index]?.id !== id);
      const placed = placeOnNowRows(orderedIds, latest.current);
      // The On Now rows first, the sections after: when the rows cannot be
      // placed, the sections stay where they are too, rather than half of
      // one move saved.
      if (placed) {
        try {
          await write(placed);
        } catch {
          return;
        }
      }
      if (!sectionsMoved) return;
      const moved = movedId && !isOnNowRowId(movedId) ? movedId : undefined;
      if (!store.reorderSections || !moved) {
        await base.reorder(sectionIds, orderToken, moved);
        return;
      }
      // Half of the move saved: said, and both lists read again.
      if (!(await store.reorderSections(sectionIds, moved)) && placed) store.sectionsNotMoved?.();
    },
    [base, store, write],
  );

  const setShown = useCallback(
    async (id: string, shown: boolean) => {
      if (!isOnNowRowId(id)) return base.setShown(id, shown);
      await change(id, (row) => ({ ...row, shown })).catch(() => undefined);
    },
    [base, change],
  );

  const setHero = useCallback(
    async (id: string, hero: boolean) => {
      // An On Now row is never the hero.
      if (!isOnNowRowId(id)) await base.setHero(id, hero);
    },
    [base],
  );

  const create = useCallback(
    async (rowDraft: RowDraft) => {
      if (rowDraft.sectionType !== TV_ON_NOW_TYPE) return base.create(rowDraft);
      const before = new Set(latest.current.map((row) => row.id));
      // A new row goes at the bottom: after the last section, below its rows.
      const row = onNowRowFromDraft(rowDraft, {
        key: `unsaved-${Date.now()}`,
        after: base.rows.at(-1)?.id ?? null,
        own: surface === "profile",
        shown: true,
        available: true,
      });
      const saved = await write([...latest.current, row]);
      const added = saved.find((entry) => entry.id !== undefined && !before.has(entry.id));
      return { newIds: added ? [onNowRowId(added)] : [] };
    },
    [base, surface, write],
  );

  const openEdit = useCallback(
    async (id: string): Promise<EditSession> => {
      if (!isOnNowRowId(id)) return base.openEdit(id);
      const row = find(id);
      if (!row) throw new Error(t("web.home.rows.links.rowMissing"));
      return { row: onNowHomeRow(row), token: row, kindLocked: !editable(row) };
    },
    [base, editable, find, t],
  );

  const reloadEdit = useCallback(
    (session: EditSession) =>
      isOnNowRowId(session.row.id) ? openEdit(session.row.id) : base.reloadEdit(session),
    [base, openEdit],
  );

  const saveRow = useCallback(
    async (session: EditSession, rowDraft: RowDraft) => {
      if (!isOnNowRowId(session.row.id)) return base.save(session, rowDraft);
      if (!find(session.row.id)) throw new RowChangedError();
      await change(session.row.id, (row) => onNowRowFromDraft(rowDraft, row));
    },
    [base, change, find],
  );

  // An On Now row keeps its icon: its cards are channels, not titles.
  const basePeek = base.peek;
  const peek = useMemo(
    () => basePeek && ((row: HomeRow) => (isOnNowRowId(row.id) ? null : basePeek(row))),
    [basePeek],
  );

  const offered = store.offered && base.page.kind === "home";
  const editing: OnNowEditing = useMemo(
    () => ({
      catalog: (catalog) => (offered ? withOnNowKind(catalog) : catalog),
      isOnNow: isOnNowRowId,
      editable: (id) => {
        if (!isOnNowRowId(id)) return true;
        const row = find(id);
        return row !== undefined && editable(row);
      },
    }),
    [editable, find, offered],
  );

  return {
    adapter: {
      ...base,
      rows: mergedRows,
      pending: base.pending || writing > 0,
      reorder,
      setShown,
      setHero,
      create,
      openEdit,
      reloadEdit,
      save: saveRow,
      peek,
    } as A,
    onNow: editing,
    write,
    latest,
  };
}

const asRead = (read: TVHomeRowsRead | undefined): OnNowRead<string> | undefined =>
  read && { rows: read.items.map(fromProfileRow), validator: read.etag };

/**
 * Settings > Home Screen with the profile's On Now rows, on Home while live
 * TV is on for it. Until the rows are read nothing on the page can change: a
 * save is a whole list, and one made without the rows would drop them. Each
 * save is sent over the rows read (If-Match), so one made over rows another
 * device changed meanwhile is refused, never taken over them.
 */
export function useOnNowProfileRows(base: ProfileHomeRowsAdapter) {
  const onHome = base.page.kind === "home";
  const live = useLiveTVAvailable({ enabled: onHome });
  const on = onHome && live.available;
  const query = useTVHomeRows({ editing: true, enabled: on });
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const data = query.data;
  const read = useMemo(() => (on ? asRead(data) : undefined), [on, data]);
  const cached = useCallback(
    () => asRead(queryClient.getQueryData<TVHomeRowsRead>(tvHomeRowsKey(profileId, true))),
    [profileId, queryClient],
  );

  const refresh = useCallback(async () => {
    // Home reads the rows only while the capabilities say there are some.
    void queryClient.invalidateQueries({ queryKey: tvKeys.capabilities(profileId) });
    await queryClient.invalidateQueries({ queryKey: tvKeys.homeRows(profileId) });
  }, [profileId, queryClient]);

  const save = useCallback(
    async (next: OnNowEditRow[], etag: string) => {
      try {
        return await replaceTVHomeRows(next.map(toProfileWrite), etag);
      } finally {
        await refresh();
      }
    },
    [refresh],
  );

  const t = useT();
  const { reorderSaved, reload: reloadSections } = base;
  const { adapter, onNow, write, latest } = useOnNowEditor(base, {
    read,
    cached,
    offered: on,
    save,
    failedText: "web.settings.homeScreen.saveFailed",
    reorderSections: reorderSaved,
    sectionsNotMoved: () => {
      toast.error(t("web.settings.homeScreen.onNowMovedOthersNot"));
      void reloadSections();
      void refresh();
    },
  });

  const remove = useCallback(
    (ids: string[]) => {
      const onNowIds = new Set(ids.filter(isOnNowRowId));
      const sections = ids.filter((id) => !onNowIds.has(id));
      if (sections.length > 0) base.remove(sections);
      if (onNowIds.size === 0) return;
      // The profile's own rows go; the administrator's are hidden, as a server section is.
      const next = latest.current.flatMap((row) => {
        if (!onNowIds.has(onNowRowId(row))) return [row];
        return row.own ? [] : [{ ...row, shown: false }];
      });
      void write(next).catch(() => undefined);
    },
    [base, latest, write],
  );

  // The sections first, the On Now rows only once they are reset: a failure
  // never deletes the On Now rows and leaves the rest as it was. When the On
  // Now rows then fail, that is said, and both lists are read again.
  const [resetting, setResetting] = useState(false);
  const reset = useCallback(() => {
    if (!on) {
      base.reset();
      return;
    }
    setResetting(true);
    base.reset((saved) => {
      if (!saved) {
        // The sections said so themselves; the On Now rows are as they were.
        setResetting(false);
        return;
      }
      void resetTVHomeRows()
        .catch(() => {
          toast.error(t("web.settings.homeScreen.onNowResetFailed"));
          void reloadSections();
        })
        .finally(() => {
          void refresh();
          setResetting(false);
        });
    });
  }, [base, on, refresh, reloadSections, t]);

  // Nothing changes until the rows are read, nor while it is not yet known
  // whether live TV is on (a reset then would leave the On Now rows out); a
  // failed read says so, with the page's Reload, which reads them again too.
  const waiting = onHome && (live.isPending || (on && query.isPending));
  const failed = on && query.isError;
  const { reload: reloadBase } = base;
  const reload = useCallback(async () => {
    await Promise.all([reloadBase(), on ? query.refetch() : undefined]);
  }, [on, query, reloadBase]);
  const { lastWriteAt } = base;
  return {
    adapter: {
      ...adapter,
      pending: adapter.pending || resetting,
      canEdit: adapter.canEdit && !waiting && !failed,
      canReorder: adapter.canReorder && !waiting && !failed,
      overridesLoading: base.overridesLoading || (waiting && base.status === "ready"),
      overridesFailed: base.overridesFailed || failed,
      reload,
      remove,
      reset,
      lastWriteAt: (id: string) => (isOnNowRowId(id) ? undefined : lastWriteAt(id)),
      catalog: onNow.catalog(base.catalog),
    } satisfies ProfileHomeRowsAdapter,
    onNow,
  };
}
