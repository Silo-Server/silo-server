import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useState, type ReactNode } from "react";
import {
  getProfileRequestPermissions,
  putProfileRequestPermissions,
  type RequestPermissionSettings,
} from "@/api/adminRequestSystem";
import { isNotFoundProblem, V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { RequestPermissionFields } from "@/components/requests/RequestPermissionFields";
import { Button } from "@/components/ui/button";
import { useAdminRequestSystem } from "@/hooks/queries/admin/requestSystem";
import { requestKeys } from "@/hooks/queries/keys";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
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

/**
 * The plugin whose permissions a household can narrow. The profile operations
 * need its plugin and capability, which only an administrator can read so
 * far: another household's main profile doesn't get this part.
 */
function useHouseholdRequestSystem(enabled: boolean) {
  const actingAdmin = useIsActingAdmin();
  return useAdminRequestSystem({ enabled: enabled && actingAdmin }).data?.active ?? undefined;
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
  const queryKey = requestKeys.profilePermissions(
    profileID ?? "",
    system ? `${system.plugin_id}/${system.capability_id}` : "",
  );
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
    onSuccess: (saved) => queryClient.setQueryData(queryKey, saved),
  });
  const [error, setError] = useState("");
  const [conflict, setConflict] = useState(false);
  const { base, draft } = staged;
  const errors = draft ? permissionErrors(draft) : {};

  async function save(): Promise<boolean> {
    if (!base || !draft || staged.changes === 0) return true;
    if (conflict || Object.keys(errors).length > 0) return false;
    setError("");
    try {
      const saved = await mutation.mutateAsync({
        settings: permissionSettings(base.rows, draft, base.settings),
        etag: base.etag,
      });
      staged.adopt({ rows: base.rows, settings: saved.settings, etag: saved.etag });
      return true;
    } catch (cause) {
      const stale = cause instanceof V2ProblemError && cause.status === 412;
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
    const result = await query.refetch();
    if (!result.data || result.isError) return;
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
        onChange={(key, row) => staged.update((all) => ({ ...all, [key]: row }))}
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

  // A plugin the server has not heard from has no permissions to show.
  const nothing = !system || isNotFoundProblem(query.error) || base?.rows.length === 0;
  return {
    isSaving: mutation.isPending,
    save,
    section: nothing ? null : (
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
        {body}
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
