import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import type { PluginInstallation } from "@/api/types";
import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useAccessGroups } from "@/hooks/queries/admin/accessGroups";
import {
  groupMappingQuery,
  useSaveGroupMapping,
  type GroupMappingEditor,
} from "@/hooks/queries/admin/groupMapping";
import { useT } from "@/i18n";
import { authProviderLabel } from "@/lib/externalSignInAdmin";

/**
 * What turning a sign-in provider off, or uninstalling it, does to the
 * accounts linked to it, read fresh while the confirmation is open.
 */
export function useSignInProviderImpact(installationId: number, open: boolean) {
  const t = useT();
  // Keeps this installation's answer once closed, so the text doesn't change
  // while the confirmation animates out.
  const query = useQuery({ ...groupMappingQuery(installationId), enabled: open });
  const groups = useAccessGroups({ enabled: open });
  // After a failed read the cache still holds the previous answer; don't show it.
  const mapping = query.isError ? undefined : query.data?.mapping;
  const linked = mapping?.linked_accounts;
  const moving = mapping?.release_accounts;
  const fallback = groups.data?.find(
    (group) => String(group.id) === mapping?.fallback_access_group_id,
  )?.name;
  const checking = open && (query.isFetching || (!!moving && groups.isLoading));
  // An older server in a rolling update leaves the counts out: unknown, not 0.
  const failed =
    !checking && (linked === undefined || moving === undefined || (moving > 0 && !fallback));
  return {
    checking,
    /** Why the counts are missing; the change itself stays possible. */
    failedText: failed ? t("web.admin.settings.signIn.provider.binding.impactUnknown") : null,
    linkedAccounts: checking || failed ? 0 : (linked ?? 0),
    rulesOn: !checking && mapping?.state === "on",
    movedText:
      !checking && !failed && moving && fallback
        ? t("web.admin.settings.signIn.groupMapping.offConfirmDescription", {
            count: moving,
            group: fallback,
          })
        : null,
  };
}

/**
 * Turning a provider off turns its group rules off but keeps them saved.
 * Call check once the provider is on again: it offers to turn them back on.
 */
export function useGroupRulesOffer(installation: PluginInstallation) {
  const t = useT();
  const queryClient = useQueryClient();
  const save = useSaveGroupMapping(installation.id);
  const [offer, setOffer] = useState<GroupMappingEditor | null>(null);
  const [error, setError] = useState<string | null>(null);

  async function check() {
    setError(null);
    setOffer(await readOffer());
  }

  /** The saved mapping to offer, or null when there is nothing to turn back on. */
  async function readOffer(): Promise<GroupMappingEditor | null> {
    try {
      const read = await queryClient.fetchQuery(groupMappingQuery(installation.id));
      const { supported, provider_active, state, rules, source, current_source } = read.mapping;
      if (!supported || !provider_active || state !== "off") return null;
      // A mapping can hold only a fallback group; its source shows it was saved.
      if (rules.length === 0 && source === "") return null;
      // Rules for other provider groups place nobody until an administrator
      // confirms the new source in Sign-in settings.
      if (source !== "" && current_source !== "" && source !== current_source) return null;
      return read;
    } catch {
      // Only an offer: the rules can still be turned on in Sign-in settings.
      return null;
    }
  }

  async function resume() {
    const mapping = offer?.mapping;
    if (!offer || !mapping?.fallback_access_group_id) return;
    setError(null);
    try {
      await save.mutateAsync({
        etag: offer.etag,
        body: {
          enabled: true,
          fallback_access_group_id: mapping.fallback_access_group_id,
          source: mapping.source || mapping.current_source,
          rules: mapping.rules,
        },
      });
      setOffer(null);
      toast.success(t("web.admin.settings.signIn.groupMapping.saved"));
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 412) {
        // Another administrator saved meanwhile: offer what is saved now, or
        // close when there is nothing left to turn on.
        const changed = t("web.admin.settings.requests.system.conflict");
        const latest = await readOffer();
        setOffer(latest);
        if (latest) setError(changed);
        else toast.error(changed);
        return;
      }
      setError(v2ErrorText(err, t("web.admin.settings.signIn.groupMapping.saveFailed")));
    }
  }

  const dialog = (
    <ConfirmDialog
      open={offer !== null}
      onOpenChange={(open) => (!open ? setOffer(null) : undefined)}
      title={t("web.admin.settings.signIn.groupMapping.resumeTitle")}
      description={t("web.admin.settings.signIn.groupMapping.resumeDescription", {
        name: authProviderLabel(installation),
      })}
      confirmLabel={t("web.admin.settings.signIn.provider.header.turnOn")}
      cancelLabel={t("web.admin.nodes.key.later")}
      isPending={save.isPending}
      error={error}
      onConfirm={(event) => {
        // Stay open until the save answers, so a refusal shows here.
        event.preventDefault();
        void resume();
      }}
    />
  );
  return { check, dialog };
}
