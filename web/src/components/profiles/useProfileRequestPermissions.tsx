import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import {
  getProfileRequestPermissions,
  putProfileRequestPermissions,
  type RequestPermissionSettings,
  type RequestSystemRef,
} from "@/api/adminRequestSystem";
import { isNotFoundProblem, V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { RequestPermissionFields } from "@/components/requests/RequestPermissionFields";
import { Button } from "@/components/ui/button";
import { requestKeys } from "@/hooks/queries/keys";
import { useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import { useT } from "@/i18n";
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

interface ProfileRecord extends RequestPermissionSettings {
  rows: PermissionRow[];
}

function recordDrafts(record: ProfileRecord): PermissionDrafts {
  return permissionDrafts(record.rows, record.settings, "profile");
}

function countChanges(draft: PermissionDrafts, base: PermissionDrafts): number {
  return changedPermissions(draft, base).length;
}

/** The plugin whose permissions a household can narrow. */
function useHouseholdRequestSystem(enabled: boolean): RequestSystemRef | undefined {
  const { plugin_id, capability_id } = useRequestSystemStatus({ enabled }).data ?? {};
  return plugin_id && capability_id ? { plugin_id, capability_id } : undefined;
}

/**
 * What a household's main profile sets for another profile's request
 * permissions, edited and saved with the profile. It can only make them
 * stricter. `profileID` is undefined when there is nothing to narrow.
 */
export function useProfileRequestPermissions(profileID: string | undefined): {
  /** The fields; null while no plugin runs requests or it adds no permission. */
  section: ReactNode;
  isSaving: boolean;
  /** Saves the edits, if any; false when they can't be saved, which the section explains. */
  save: () => Promise<boolean>;
} {
  const t = useT();
  const queryClient = useQueryClient();
  const system = useHouseholdRequestSystem(profileID !== undefined);
  const systemKey = system ? `${system.plugin_id}/${system.capability_id}` : "";
  const queryKey = requestKeys.profilePermissions(profileID ?? "", systemKey);
  const query = useQuery({
    queryKey,
    queryFn: () => getProfileRequestPermissions(system!, profileID!),
    enabled: system !== undefined && profileID !== undefined,
    retry: false,
  });
  const source = useMemo(
    (): ProfileRecord | undefined =>
      query.data && {
        rows: permissionRows(query.data.permissions),
        settings: query.data.settings,
        etag: query.data.etag,
      },
    [query.data],
  );
  const staged = useStagedDraft(source, recordDrafts, countChanges);
  const mutation = useMutation({
    retry: false,
    mutationFn: (save: RequestPermissionSettings) =>
      putProfileRequestPermissions(system!, profileID!, save),
  });
  const [error, setError] = useState("");
  const [conflict, setConflict] = useState(false);
  // Edits of one plugin's permissions mean nothing once another runs requests.
  const [editedSystem, setEditedSystem] = useState(systemKey);
  if (editedSystem !== systemKey) {
    setEditedSystem(systemKey);
    staged.clear();
    setConflict(false);
    setError("");
  }
  // A save or a reload can end after another plugin took over, and a reload
  // after newer edits. What it brings then belongs to nothing on screen.
  const { base, draft } = staged;
  const shownSystem = useRef(systemKey);
  useEffect(() => {
    shownSystem.current = systemKey;
  }, [systemKey]);
  // Counts edits and saves. The draft itself also changes when a clean one
  // follows the server, which a reload has to survive.
  const edits = useRef(0);
  const errors = draft ? permissionErrors(draft) : {};

  async function save(): Promise<boolean> {
    if (!system || !base || !draft || staged.changes === 0) return true;
    if (conflict || Object.keys(errors).length > 0) return false;
    setError("");
    try {
      const saved = await mutation.mutateAsync({
        settings: permissionSettings(base.rows, draft, base.settings),
        etag: base.etag,
      });
      queryClient.setQueryData(queryKey, saved);
      if (shownSystem.current === systemKey) {
        edits.current += 1;
        staged.adopt({ rows: base.rows, settings: saved.settings, etag: saved.etag });
      }
      return true;
    } catch (cause) {
      const stale =
        shownSystem.current === systemKey &&
        cause instanceof V2ProblemError &&
        cause.status === 412;
      setConflict(stale);
      setError(
        stale
          ? t("web.requests.permissions.household.conflict")
          : v2ErrorText(cause, t("web.requests.permissions.household.saveFailed")),
      );
      return false;
    }
  }

  async function reload() {
    const before = edits.current;
    const result = await query.refetch();
    if (!result.data || result.isError) return;
    if (shownSystem.current !== systemKey || edits.current !== before) return;
    staged.adopt({
      rows: permissionRows(result.data.permissions),
      settings: result.data.settings,
      etag: result.data.etag,
    });
    setConflict(false);
    setError("");
  }

  let body: ReactNode;
  if (base && draft) {
    body = (
      <RequestPermissionFields
        rows={base.rows}
        scope="profile"
        draft={draft}
        onChange={(key, row) => {
          edits.current += 1;
          staged.update((all) => ({ ...all, [key]: row }));
        }}
        errors={errors}
        inheritLabel={t("web.requests.permissions.household.inherit")}
        disabled={mutation.isPending}
      />
    );
  } else if (query.isError) {
    body = (
      <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
        <p>{t("web.requests.permissions.household.loadFailed")}</p>
        <Button type="button" variant="outline" size="sm" onClick={() => void query.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  } else {
    body = (
      <p role="status" className="text-muted-foreground text-sm">
        {t("web.requests.permissions.household.loading")}
      </p>
    );
  }

  // A plugin the server has not heard from has no permissions to show. A save
  // that failed is still explained.
  const nothing = !system || isNotFoundProblem(query.error) || base?.rows.length === 0;
  return {
    isSaving: mutation.isPending,
    save,
    section:
      nothing && !error ? null : (
        <section
          aria-labelledby="profile-request-permissions"
          className="border-border space-y-4 rounded-md border p-4"
        >
          <div className="space-y-1">
            <h3 id="profile-request-permissions" className="text-sm font-semibold">
              {t("web.requests.permissions.household.heading")}
            </h3>
            <p className="text-muted-foreground text-sm">
              {t("web.requests.permissions.household.intro")}
            </p>
          </div>
          {nothing ? null : body}
          {error ? (
            <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
              <p className="text-destructive">{error}</p>
              {conflict ? (
                <Button type="button" variant="outline" size="sm" onClick={() => void reload()}>
                  {t("web.requests.permissions.household.reload")}
                </Button>
              ) : null}
            </div>
          ) : null}
        </section>
      ),
  };
}
