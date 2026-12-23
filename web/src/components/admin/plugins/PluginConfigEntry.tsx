import { useState } from "react";

import type { PluginConfigSchema, PluginInstallation } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import {
  useAddPluginConfigEntry,
  useRemovePluginConfigEntry,
  useSavePluginConfig,
  useTestPluginConfig,
} from "@/hooks/queries/admin/plugins";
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

/** Names an entry that is not saved yet, to the server's connection check too. */
export const NEW_ENTRY = "new";

/**
 * One of a plugin's settings: its form, checked and saved on its own. With
 * `entry`, one of the entries of a setting there can be several of.
 */
export function PluginConfigEntry({
  installation,
  schema,
  entry,
  onDirtyChange,
  onClosed,
}: {
  installation: PluginInstallation;
  schema: PluginConfigSchema;
  /** NEW_ENTRY, or what follows the schema's key and a slash in the entry's key. */
  entry?: { id: string; name: string };
  onDirtyChange?: (dirty: boolean) => void;
  /** A new entry was added, or given up. */
  onClosed?: () => void;
}) {
  const t = useT();
  const save = useSavePluginConfig();
  const add = useAddPluginConfigEntry();
  const removeEntry = useRemovePluginConfigEntry();
  const test = useTestPluginConfig();
  const [removing, setRemoving] = useState(false);
  const key = entry ? `${schema.key}/${entry.id}` : schema.key;
  const isNew = entry?.id === NEW_ENTRY;
  const saved = savedEntry(installation, key);
  const managed = ownValue(installation.env_managed?.config_fields, key) ?? [];
  const configured = isConfigured(installation, key);
  // A connection the plugin can do without is taken away as a whole.
  const removable =
    configured &&
    (entry !== undefined || (!schema.required && Boolean(schema.destination_fields?.length))) &&
    managed.length === 0;

  async function store(value: Record<string, unknown>, clearSecrets: string[]) {
    try {
      if (isNew) {
        await add.mutateAsync({ id: installation.id, body: { schema_key: schema.key, value } });
        onClosed?.();
      } else {
        await save.mutateAsync({
          id: installation.id,
          body: { key, value, clear_secrets: clearSecrets },
        });
      }
      onDirtyChange?.(false);
      return {};
    } catch (error) {
      // The hook has said that it failed; the form marks the fields.
      return refusedFields(error);
    }
  }

  function giveUp() {
    onDirtyChange?.(false);
    onClosed?.();
  }

  async function remove() {
    if (entry) {
      try {
        await removeEntry.mutateAsync({
          id: installation.id,
          body: { schema_key: schema.key, entry_id: entry.id },
        });
        onDirtyChange?.(false);
      } catch {
        // The hook has said that it failed.
      }
      return;
    }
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
        idPrefix={`${installation.id}-${key}`}
        isSaving={save.isPending || add.isPending || removeEntry.isPending}
        isTesting={test.isPending}
        onTest={
          installation.connection_check_supported
            ? (_schemaKey, value, clearSecrets) =>
                test.mutateAsync({
                  id: installation.id,
                  body: { key, value, clear_secrets: clearSecrets },
                })
            : undefined
        }
        onSave={(_key, value, clearSecrets) => store(value, clearSecrets)}
        onRemove={isNew ? giveUp : removable ? () => setRemoving(true) : undefined}
        onDraftChange={() => onDirtyChange?.(true)}
      />
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={t("web.admin.plugins.configForm.removeTitle", {
          name: entry?.name ?? configTitle(schema),
        })}
        description={t("web.admin.plugins.configForm.removeDescription")}
        confirmLabel={t("web.admin.plugins.configForm.remove")}
        onConfirm={() => void remove()}
        isPending={save.isPending || removeEntry.isPending}
      />
    </>
  );
}
