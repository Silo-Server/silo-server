import { useId, useRef, useState } from "react";
import { Link } from "react-router";
import { toast } from "sonner";
import type {
  AdminRequestSystem,
  RequestSystemOption,
  RequestSystemRef,
} from "@/api/adminRequestSystem";
import { isRequestEditorConflict } from "@/api/v2/adminRequests";
import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { useUpdateAdminRequestSystem } from "@/hooks/queries/admin/requestSystem";
import { useT, type MessageKey } from "@/i18n";
import { FieldGroup } from "./FieldGroup";
import { SettingField, SettingFieldStatus } from "./SettingField";

const BUILT_IN = "built-in";

function refValue(ref: RequestSystemRef | null): string {
  return ref ? `${ref.plugin_id}/${ref.capability_id}` : BUILT_IN;
}

/**
 * What runs media requests: Silo's built-in system or a plugin. A choice is
 * asked about and saved on its own, apart from the page's staged settings.
 */
export function RequestSystemGroup({
  system,
  settingsShown,
}: {
  system: AdminRequestSystem;
  /** The page shows the plugin's settings itself, so no link to them is needed. */
  settingsShown: boolean;
}) {
  const t = useT();
  const update = useUpdateAdminRequestSystem();
  // undefined while nothing is asked; null asks about the built-in system.
  const [asked, setAsked] = useState<RequestSystemOption | null | undefined>(undefined);
  const [importExisting, setImportExisting] = useState(false);
  const importHelp = useId();
  const [error, setError] = useState<string | null>(null);
  // Set as the confirm button is pressed, which would also close the dialog.
  const switching = useRef(false);

  const { active, available } = system;
  const builtInName = t("web.admin.settings.requests.system.builtIn");
  const optionOf = (ref: RequestSystemRef | null) =>
    available.find((option) => refValue(option) === refValue(ref));
  const nameOf = (ref: RequestSystemRef | null) =>
    ref ? (optionOf(ref)?.name ?? ref.plugin_id) : builtInName;
  const current = active ? optionOf(active) : undefined;

  function failure(cause: unknown, otherwise: MessageKey): string {
    return isRequestEditorConflict(cause)
      ? t("web.admin.settings.requests.system.conflict")
      : v2ErrorText(cause, t(otherwise));
  }

  async function switchTo(next: RequestSystemOption | null) {
    const importing = next?.can_import && importExisting;
    setError(null);
    switching.current = true;
    try {
      await update.mutateAsync({
        current: system,
        // Another plugin gets to see addresses only once someone says so again.
        change: {
          active: next && { plugin_id: next.plugin_id, capability_id: next.capability_id },
          share_requester_email: false,
          ...(importing && { import_existing: true }),
        },
      });
      setAsked(undefined);
      toast.success(t("web.admin.settings.requests.system.saved"));
    } catch (cause) {
      // The plugin can explain which settings need attention. A generic
      // validation message would hide that guidance in translated interfaces.
      const refusal =
        importing &&
        cause instanceof V2ProblemError &&
        cause.problemType === "validation_failed" &&
        !cause.problem.errors?.length &&
        cause.problem.detail;
      setError(refusal || failure(cause, "web.admin.settings.requests.system.saveFailed"));
    } finally {
      switching.current = false;
    }
  }

  async function shareEmail(share: boolean) {
    try {
      await update.mutateAsync({
        current: system,
        change: { active, share_requester_email: share },
      });
      toast.success(t("web.admin.settings.requests.system.shareEmailSaved"));
    } catch (cause) {
      toast.error(failure(cause, "web.admin.settings.requests.system.shareEmailFailed"));
    }
  }

  return (
    <FieldGroup label={t("web.admin.settings.requests.system.label")}>
      <SettingField
        label={t("web.admin.settings.requests.system.choice")}
        type="select"
        description={t("web.admin.settings.requests.system.choiceDescription")}
        options={[
          { value: BUILT_IN, label: builtInName },
          ...available.map((option) => ({ value: refValue(option), label: option.name })),
          // A plugin that is gone still has the requests until another choice is made.
          ...(active && !current
            ? [
                {
                  value: refValue(active),
                  label: t("web.admin.settings.requests.system.missing", {
                    plugin: active.plugin_id,
                  }),
                },
              ]
            : []),
        ]}
        value={refValue(active)}
        onChange={(value) => {
          if (value === refValue(active)) return;
          setError(null);
          setImportExisting(false);
          setAsked(available.find((option) => refValue(option) === value) ?? null);
        }}
        disabled={update.isPending}
        status={
          active && !system.ready ? (
            <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
              <SettingFieldStatus tone="warn">
                {system.problem
                  ? t("web.admin.settings.requests.system.notReady", {
                      name: nameOf(active),
                      problem: system.problem,
                    })
                  : t("web.admin.settings.requests.system.notReadyNoReason", {
                      name: nameOf(active),
                    })}
              </SettingFieldStatus>
              {settingsShown ? null : (
                <Button asChild variant="link" size="sm" className="h-auto p-0">
                  <Link to={`/admin/plugins/${encodeURIComponent(active.plugin_id)}`}>
                    {t("web.admin.settings.requests.system.openSettings")}
                  </Link>
                </Button>
              )}
            </span>
          ) : undefined
        }
      />
      {current?.uses_requester_email ? (
        <SettingField
          label={t("web.admin.settings.requests.system.shareEmail")}
          type="toggle"
          description={t("web.admin.settings.requests.system.shareEmailDescription", {
            name: current.name,
          })}
          value={String(system.share_requester_email)}
          onChange={(value) => void shareEmail(value === "true")}
          disabled={update.isPending}
        />
      ) : null}
      <ConfirmDialog
        open={asked !== undefined}
        onOpenChange={(open) => {
          // It stays open until the plugin has answered, to show a refusal.
          if (!open && !switching.current) setAsked(undefined);
        }}
        title={t("web.admin.settings.requests.system.confirmTitle", {
          name: nameOf(asked ?? null),
        })}
        description={
          <>
            {t("web.admin.settings.requests.system.confirmNew", { name: nameOf(asked ?? null) })}{" "}
            {active
              ? t("web.admin.settings.requests.system.confirmStayPlugin", { name: nameOf(active) })
              : t("web.admin.settings.requests.system.confirmStayBuiltIn")}
            {asked?.can_import ? (
              <span className="mt-4 flex items-start gap-2 text-start">
                <Checkbox
                  id={`${importHelp}-option`}
                  aria-describedby={importHelp}
                  className="mt-0.5"
                  checked={importExisting}
                  disabled={update.isPending}
                  onCheckedChange={(value) => {
                    setImportExisting(value === true);
                    setError(null);
                  }}
                />
                <span className="min-w-0">
                  <label htmlFor={`${importHelp}-option`} className="text-foreground font-medium">
                    {t("web.admin.settings.requests.system.importExisting")}
                  </label>
                  <span id={importHelp} className="mt-1 block">
                    {t("web.admin.settings.requests.system.importExistingHelp")}
                  </span>
                </span>
              </span>
            ) : null}
          </>
        }
        confirmLabel={t("web.admin.settings.requests.system.confirm")}
        onConfirm={() => {
          if (asked !== undefined) void switchTo(asked);
        }}
        isPending={update.isPending}
        error={error}
      />
    </FieldGroup>
  );
}
