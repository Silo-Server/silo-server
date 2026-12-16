import { useState } from "react";

import type { AccessGroup } from "@/api/types";
import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  useAccountGroupManagement,
  useSetAccessGroupPinned,
} from "@/hooks/queries/admin/groupMapping";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import { useT } from "@/i18n";
import { authProviderLabel } from "@/lib/externalSignInAdmin";

/**
 * Under an account's access group: whether a sign-in provider's group rules
 * set it, or an administrator keeps it, with the switch between the two.
 * Nothing shows for an account no mapped provider is linked to; a failed
 * read shows an error with a retry rather than looking like one.
 */
export function AccessGroupManagement({
  userId,
  groups,
  manageable,
}: {
  userId: number;
  groups: AccessGroup[];
  manageable: boolean;
}) {
  const t = useT();
  const state = useAccountGroupManagement(userId, true);
  const setPinned = useSetAccessGroupPinned(userId);
  const installations = useAdminPluginInstallations();
  const [error, setError] = useState<string | null>(null);
  if (!state.data) {
    if (!state.isError) return null;
    return (
      <div className="mt-1 space-y-1 text-xs">
        <p className="text-destructive" role="alert">
          {t("web.admin.users.detail.access.groupManagement.loadFailed")}
        </p>
        <Button
          variant="link"
          size="sm"
          className="h-auto p-0 text-xs"
          disabled={state.isFetching}
          onClick={() => void state.refetch()}
        >
          {t("web.admin.users.detail.access.groupManagement.retry")}
        </Button>
      </div>
    );
  }
  const provider = state.data.provider;
  if (!provider) return null;

  const installation = installations.data?.find(
    (candidate) => String(candidate.id) === provider.installation_id,
  );
  const name = installation ? authProviderLabel(installation) : provider.plugin_id;

  const expected =
    groups.find((group) => String(group.id) === provider.expected_access_group_id)?.name ?? "";
  function statusText(pinned: boolean, managed: boolean, reason: string): string {
    if (pinned)
      return t("web.admin.users.detail.access.groupManagement.pinned", { provider: name });
    if (!managed)
      return t("web.admin.users.detail.access.groupManagement.mappingOff", { provider: name });
    if (reason === "rule")
      return t("web.admin.users.detail.access.groupManagement.managedByRule", {
        provider: name,
        group: expected,
      });
    if (reason === "source_changed")
      return t("web.admin.users.detail.access.groupManagement.sourceChanged", { provider: name });
    return t("web.admin.users.detail.access.groupManagement.managedFallback", {
      provider: name,
      group: expected,
    });
  }
  const text = statusText(state.data.pinned, provider.managed, provider.reason);

  async function toggle(pinned: boolean) {
    setError(null);
    try {
      await setPinned.mutateAsync(pinned);
    } catch (err) {
      setError(v2ErrorText(err, t("web.admin.users.detail.access.groupManagement.failed")));
    }
  }

  return (
    <div className="text-muted-foreground mt-1 space-y-1 text-xs">
      <p>{text}</p>
      {state.data.pending ? (
        <p>{t("web.admin.users.detail.access.groupManagement.pending")}</p>
      ) : null}
      {manageable ? (
        <Button
          variant="link"
          size="sm"
          className="h-auto p-0 text-xs"
          disabled={setPinned.isPending}
          onClick={() => void toggle(!state.data.pinned)}
        >
          {state.data.pinned
            ? t("web.admin.users.detail.access.groupManagement.unpin", { provider: name })
            : t("web.admin.users.detail.access.groupManagement.pin")}
        </Button>
      ) : null}
      {error ? (
        <p className="text-destructive" role="alert">
          {error}
        </p>
      ) : null}
    </div>
  );
}
