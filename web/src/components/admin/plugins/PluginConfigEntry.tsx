import { useState } from "react";

import type { PluginConfigSchema, PluginInstallation } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useSavePluginConfig, useTestPluginConfig } from "@/hooks/queries/admin/plugins";
import { useT } from "@/i18n";

import {
  adminFormForConfigSchema,
  configTitle,
  isConfigured,
  savedEntry,
} from "./configSchemaAdminForm";
import { PluginConfigForm } from "./PluginConfigForm";
import { isSecretField, ownValue } from "./schemaFormUtils";

const VALUE_LOCATION = "body.value.";

/** What a refused save says about each field. */
function refusedFields(error: unknown): Record<string, string> {
  if (!(error instanceof V2ProblemError)) return {};
  return Object.fromEntries(
    (error.problem.errors ?? [])
      .filter((item) => item.location?.startsWith(VALUE_LOCATION))
      .map((item) => [item.location!.slice(VALUE_LOCATION.length), item.detail ?? error.message]),
  );
}

/** One of a plugin's settings: its form, checked and saved on its own. */
export function PluginConfigEntry({
  installation,
  schema,
  onDirtyChange,
}: {
  installation: PluginInstallation;
  schema: PluginConfigSchema;
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const t = useT();
  const save = useSavePluginConfig();
  const test = useTestPluginConfig();
  const [removing, setRemoving] = useState(false);
  const saved = savedEntry(installation, schema.key);
  const managed = ownValue(installation.env_managed?.config_fields, schema.key) ?? [];
  const configured = isConfigured(installation, schema.key);
  // A connection the plugin can do without is taken away as a whole.
  const removable =
    configured &&
    !schema.required &&
    Boolean(schema.destination_fields?.length) &&
    managed.length === 0;

  async function store(value: Record<string, unknown>, clearSecrets: string[]) {
    try {
      await save.mutateAsync({
        id: installation.id,
        body: { key: schema.key, value, clear_secrets: clearSecrets },
      });
      onDirtyChange?.(false);
      return {};
    } catch (error) {
      // The hook has said that it failed; the form marks the fields.
      return refusedFields(error);
    }
  }

  async function remove() {
    const fields = adminFormForConfigSchema(schema)?.fields ?? [];
    const cleared = fields
      .filter((field) => !isSecretField(field))
      .map((field) => [field.key, null]);
    await store(Object.fromEntries(cleared), saved?.configured_secrets ?? []);
    setRemoving(false);
  }

  return (
    <>
      <PluginConfigForm
        // A connection that was removed leaves nothing of itself in the form.
        key={String(configured)}
        bare
        schema={schema}
        value={saved?.value}
        configuredSecrets={saved?.configured_secrets}
        managedFields={managed}
        idPrefix={`${installation.id}-${schema.key}`}
        isSaving={save.isPending}
        isTesting={test.isPending}
        onTest={
          installation.connection_check_supported
            ? (key, value, clearSecrets) =>
                test.mutateAsync({
                  id: installation.id,
                  body: { key, value, clear_secrets: clearSecrets },
                })
            : undefined
        }
        onSave={(_key, value, clearSecrets) => store(value, clearSecrets)}
        onRemove={removable ? () => setRemoving(true) : undefined}
        onDraftChange={() => onDirtyChange?.(true)}
      />
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={t("web.admin.plugins.configForm.removeTitle", { name: configTitle(schema) })}
        description={t("web.admin.plugins.configForm.removeDescription")}
        confirmLabel={t("web.admin.plugins.configForm.remove")}
        onConfirm={() => void remove()}
        isPending={save.isPending}
      />
    </>
  );
}
