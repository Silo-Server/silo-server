import { useEffect, useMemo, useRef, useState } from "react";
import type {
  RequestPermissionCatalog,
  RequestPermissionScope,
  RequestPermissionSettings,
  RequestSystemRef,
} from "@/api/adminRequestSystem";
import type { AdminAuthority } from "@/api/v2/adminAuthority";
import { isRequestEditorConflict } from "@/api/v2/adminRequests";
import {
  useRequestPermissionCatalog,
  useRequestPermissionSettings,
  useSaveRequestPermissions,
} from "@/hooks/queries/admin/requestSystem";
import {
  changedPermissions,
  permissionDrafts,
  permissionErrors,
  permissionRows,
  permissionSettings,
  type PermissionDrafts,
  type PermissionRow,
} from "@/lib/requestPermissions";
import { useStagedDraft } from "@/pages/admin-settings/useStagedDraft";

/** What a scope says about a system's permissions, as one record to edit. */
interface PermissionRecord {
  rows: PermissionRow[];
  kind: RequestPermissionScope["kind"];
  saved: RequestPermissionSettings;
  catalogETag: string;
  /** Changes with either: a new catalog brings new rows. */
  etag: string;
}

function permissionRecord(
  catalog: Pick<RequestPermissionCatalog, "etag"> & { rows: PermissionRow[] },
  saved: RequestPermissionSettings,
  kind: RequestPermissionScope["kind"],
): PermissionRecord {
  return {
    rows: catalog.rows,
    kind,
    saved,
    catalogETag: catalog.etag,
    etag: `${catalog.etag} ${saved.etag}`,
  };
}

function recordDrafts(record: PermissionRecord): PermissionDrafts {
  return permissionDrafts(record.rows, record.saved.settings, record.kind);
}

function countChanges(draft: PermissionDrafts, base: PermissionDrafts): number {
  return changedPermissions(draft, base).length;
}

/**
 * A staged edit of the server's or a group's request permissions, saved with
 * the rest of its page. `system` is undefined while the built-in system runs:
 * nothing is read then, and there is nothing to show.
 */
export function useStagedRequestPermissions(
  system: RequestSystemRef | undefined,
  scope: RequestPermissionScope,
  authority?: AdminAuthority,
) {
  const catalog = useRequestPermissionCatalog(system, authority);
  const settings = useRequestPermissionSettings(system, scope, authority);
  const saveSettings = useSaveRequestPermissions();
  const [conflict, setConflict] = useState(false);
  const { kind } = scope;
  const source = useMemo(
    () =>
      catalog.data && settings.data
        ? permissionRecord(
            { etag: catalog.data.etag, rows: permissionRows(catalog.data.permissions) },
            settings.data,
            kind,
          )
        : undefined,
    [catalog.data, settings.data, kind],
  );
  const staged = useStagedDraft(source, recordDrafts, countChanges);
  // Edits of one system's permissions mean nothing once another runs requests.
  const systemKey = system ? `${system.plugin_id}/${system.capability_id}` : "";
  const [editedSystem, setEditedSystem] = useState(systemKey);
  if (editedSystem !== systemKey) {
    setEditedSystem(systemKey);
    staged.clear();
    setConflict(false);
  }
  // A save or a reload can end after another system took over, and a reload
  // after newer edits. What it brings then belongs to nothing on screen.
  const { draft } = staged;
  const shownSystem = useRef(systemKey);
  useEffect(() => {
    shownSystem.current = systemKey;
  }, [systemKey]);
  // Counts edits and saves. The draft itself also changes when a clean one
  // follows the server, which a reload has to survive.
  const edits = useRef(0);
  const errors = staged.draft ? permissionErrors(staged.draft) : {};

  return {
    base: staged.base,
    draft: staged.draft,
    update: (change: (draft: PermissionDrafts) => PermissionDrafts) => {
      edits.current += 1;
      staged.update(change);
    },
    changes: staged.changes,
    errors,
    /** The edits can't be saved as they are. */
    blocked: staged.changes > 0 && (conflict || Object.keys(errors).length > 0),
    conflict,
    isSaving: saveSettings.isPending,
    loadFailed: (catalog.isError || settings.isError) && !staged.base,
    /**
     * Saves the staged edits. False when they were out of date, which `conflict`
     * then says. Any other failure is thrown, as is that one once another
     * system runs requests: there is nothing left to reload.
     */
    save: async (): Promise<boolean> => {
      const { base } = staged;
      if (!system || !base || !draft) return true;
      try {
        const saved = await saveSettings.mutateAsync({
          system,
          scope,
          authority,
          save: {
            settings: permissionSettings(base.rows, draft, base.saved.settings),
            etag: base.saved.etag,
          },
        });
        if (shownSystem.current === systemKey) {
          edits.current += 1;
          staged.adopt(permissionRecord({ etag: base.catalogETag, rows: base.rows }, saved, kind));
        }
        return true;
      } catch (error) {
        if (shownSystem.current !== systemKey || !isRequestEditorConflict(error)) throw error;
        setConflict(true);
        return false;
      }
    },
    discard: () => {
      staged.reset();
      setConflict(false);
    },
    /**
     * Starts over from what the server has now, unless there are newer edits by
     * then; false when it can't be read.
     */
    reload: async (): Promise<boolean> => {
      const before = edits.current;
      const [newCatalog, newSettings] = await Promise.all([catalog.refetch(), settings.refetch()]);
      if (shownSystem.current !== systemKey) return true;
      if (newCatalog.isError || newSettings.isError || !newCatalog.data || !newSettings.data) {
        return false;
      }
      if (edits.current !== before) return true;
      staged.adopt(
        permissionRecord(
          { etag: newCatalog.data.etag, rows: permissionRows(newCatalog.data.permissions) },
          newSettings.data,
          kind,
        ),
      );
      setConflict(false);
      return true;
    },
  };
}
