import type { PluginInstallation } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useSignInProviderImpact } from "@/components/admin/plugins/useSignInProviderChange";
import { useT } from "@/i18n";
import { authProviderLabel } from "@/lib/externalSignInAdmin";

/** Asks before a sign-in provider is turned off, naming the accounts it moves. */
export function TurnOffSignInDialog({
  installation,
  open,
  onOpenChange,
  blocked = false,
  isPending,
  onConfirm,
}: {
  installation: PluginInstallation;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Password sign-in is off, so the server refuses turning this off. */
  blocked?: boolean;
  isPending: boolean;
  onConfirm: () => void;
}) {
  const t = useT();
  const name = authProviderLabel(installation);
  const impact = useSignInProviderImpact(installation.id, open && !blocked);
  const items = [
    impact.failedText,
    impact.movedText,
    impact.rulesOn ? t("web.admin.settings.signIn.provider.binding.turnOffRules", { name }) : null,
  ].filter((item) => item !== null);
  return (
    <ConfirmDialog
      open={open}
      onOpenChange={onOpenChange}
      title={t("web.admin.settings.signIn.provider.binding.turnOffTitle", { name })}
      // With password sign-in off this is the last provider people can use,
      // and the server refuses turning it off (sign_in_provider_required).
      description={
        blocked
          ? t("web.admin.settings.signIn.provider.binding.turnOffBlocked", { name })
          : t("web.admin.settings.signIn.provider.binding.turnOffDescription", { name })
      }
      bullets={
        blocked ? undefined : { label: t("web.admin.settings.signIn.groupMapping.title"), items }
      }
      confirmLabel={t("web.admin.settings.signIn.provider.binding.turnOffConfirm")}
      variant="destructive"
      confirmDisabled={blocked}
      onConfirm={onConfirm}
      isPending={isPending || impact.checking}
    />
  );
}
