/**
 * Admin Home rows with the administrator's On Now rows: listed among Home's
 * sections, saved through their own route.
 */
import { useCallback, useMemo } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority, type Guarded } from "@/api/v2/adminTv";
import {
  readAdminTVHomeRows,
  replaceAdminTVHomeRows,
  type AdminTVHomeRow,
} from "@/api/v2/tvHomeRows";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
import type { AdminHomeRows, BatchFailure } from "@/hooks/queries/homeRows/useAdminHomeRows";
import { tvKeys } from "@/hooks/queries/tvKeys";
import { useOnNowEditor, type OnNowRead } from "@/hooks/queries/homeRows/useOnNowEditing";
import {
  fromAdminRow,
  isOnNowRowId,
  onNowRowId,
  toAdminWrite,
  type OnNowEditRow,
} from "@/lib/homeRows/onNowEditing";

type AdminRead = Guarded<AdminTVHomeRow[]>;

const asRead = (read: AdminRead | undefined): OnNowRead<AdminRead> | undefined =>
  read && { rows: read.value.map(fromAdminRow), validator: read };

/**
 * Admin Home rows with the administrator's On Now rows, on Home. They are
 * read and kept per acting profile, as every admin TV read is: a switch of
 * profile reads them again rather than writing over another's validator.
 */
export function useOnNowAdminRows(base: AdminHomeRows) {
  const onHome = base.page.kind === "home";
  const settings = useAdminTvSettings();
  const queryClient = useQueryClient();
  const context = captureProfileRequestContext();
  const scope = adminTvScope(context);
  const profileId = context?.profileId ?? null;
  const key = useMemo(() => [...adminTvKeys.all(scope), "homeRows"] as const, [scope]);
  const query = useQuery({
    queryKey: key,
    queryFn: () => readAdminTVHomeRows(context ?? captureAdminTvAuthority()),
    enabled: onHome && context !== null,
    retry: false,
    staleTime: 30_000,
  });
  const data = query.data;
  const read = useMemo(() => (onHome ? asRead(data) : undefined), [onHome, data]);
  const cached = useCallback(
    () => asRead(queryClient.getQueryData<AdminRead>(key)),
    [key, queryClient],
  );

  const save = useCallback(
    async (next: OnNowEditRow[], over: AdminRead) => {
      try {
        const saved = await replaceAdminTVHomeRows(over, next.map(toAdminWrite));
        queryClient.setQueryData(key, saved);
        // This profile's Home reads the rows only while its capabilities say there are some.
        void queryClient.invalidateQueries({
          queryKey: tvKeys.capabilities(profileId),
        });
        return saved;
      } catch (error) {
        await queryClient.invalidateQueries({ queryKey: key });
        throw error;
      }
    },
    [key, profileId, queryClient],
  );

  const { adapter, onNow, write, latest } = useOnNowEditor(base, {
    read,
    cached,
    offered: settings.data?.value.enabled === true,
    save,
    failedText: "web.admin.homeRows.row.saveFailed",
  });

  const setShownMany = useCallback(
    async (ids: string[], shown: boolean) => {
      const onNowIds = new Set(ids.filter(isOnNowRowId));
      const sections = ids.filter((id) => !onNowIds.has(id));
      const changed = latest.current.filter(
        (row) => onNowIds.has(onNowRowId(row)) && row.shown !== shown,
      );
      // One report for the batch: an On Now write that fails is one of its
      // failures, said once with the sections', not a toast of its own.
      const onNowWrite =
        changed.length > 0
          ? write(
              latest.current.map((row) =>
                onNowIds.has(onNowRowId(row)) ? { ...row, shown } : row,
              ),
              { quiet: true },
            ).then(
              () => ({ changedIds: changed.map(onNowRowId), failures: [] as BatchFailure[] }),
              (error: unknown) => ({
                changedIds: [] as string[],
                failures: changed.map(
                  (row): BatchFailure => ({
                    id: onNowRowId(row),
                    title: row.title,
                    reason: "failed",
                    message: error instanceof Error ? error.message : undefined,
                  }),
                ),
              }),
            )
          : Promise.resolve({ changedIds: [] as string[], failures: [] as BatchFailure[] });
      const [result, onNow] = await Promise.all([
        sections.length > 0
          ? base.setShownMany(sections, shown)
          : Promise.resolve({ changedIds: [] as string[], failures: [] as BatchFailure[] }),
        onNowWrite,
      ]);
      return {
        changedIds: [...result.changedIds, ...onNow.changedIds],
        failures: [...result.failures, ...onNow.failures],
      };
    },
    [base, latest, write],
  );

  /** Deletes On Now rows, with every profile's choice about them. */
  const deleteOnNow = useCallback(
    (ids: string[]) => {
      const gone = new Set(ids);
      return write(latest.current.filter((row) => !gone.has(onNowRowId(row))));
    },
    [latest, write],
  );

  return {
    adapter: { ...adapter, setShownMany } satisfies AdminHomeRows,
    onNow,
    deleteOnNow,
    /** The On Now rows could not be read: the page says so and offers to read them again. */
    loadFailed: onHome && query.isError,
    retry: () => void query.refetch(),
  };
}
