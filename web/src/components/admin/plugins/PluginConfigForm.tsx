import { useEffect, useEffectEvent, useMemo, useRef, useState } from "react";

import type {
  PluginAdminForm,
  PluginAdminFormField,
  PluginConfigCheckResponse,
  PluginConfigSchema,
} from "@/api/types";
import { ConnectionCheckAction } from "@/components/admin/ConnectionCheckAction";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";

import { adminFormForConfigSchema, formValuesFromConfig } from "./configSchemaAdminForm";
import { SavedSecretsList } from "./SavedSecrets";
import { SchemaForm } from "./SchemaForm";
import {
  buildSchemaValues,
  isSecretField,
  parseFieldTypes,
  withSavedSecrets,
  type BuildSchemaValuesOptions,
} from "./schemaFormUtils";

type PluginConfigValue = Record<string, unknown>;

const EMPTY_FIELDS: PluginAdminFormField[] = [];
const NO_MANAGED_FIELDS: readonly string[] = [];
const NO_ERRORS: Record<string, string> = {};
// Global config saves merge into the stored value, so an emptied field must
// be sent as an explicit clear or the stored value stays.
const SAVE_OPTIONS: BuildSchemaValuesOptions = { explicitClears: true };

type Props = {
  schema: PluginConfigSchema;
  value?: PluginConfigValue;
  configuredSecrets?: string[];
  managedFields?: readonly string[];
  /** Saves the entry. A refused save answers with what to change, by field. */
  onSave: (
    key: string,
    value: PluginConfigValue,
    clearSecrets: string[],
  ) => void | Promise<Record<string, string>>;
  /** Offers to take the whole entry away, in place of clearing its secrets one by one. */
  onRemove?: () => void;
  onTest?: (
    key: string,
    value: PluginConfigValue,
    clearSecrets: string[],
  ) => Promise<PluginConfigCheckResponse>;
  isSaving?: boolean;
  isTesting?: boolean;
  /**
   * Reports each edit as the entry it would save, so a page can test staged
   * entries together (the Sign-in page's connection test).
   */
  onDraftChange?: (key: string, value: PluginConfigValue, clearSecrets: string[]) => void;
  /**
   * Leave out the form's own title, description, and border, for a page panel
   * that already shows them.
   */
  bare?: boolean;
  /**
   * Prefix for the field ids, schema.key by default. A page that shows the
   * same schema key for several plugins must pass one that tells them apart,
   * or the labels of one form point at another's inputs.
   */
  idPrefix?: string;
};

/**
 * A plugin's settings entry. When the plugin offers live choices (the folders
 * on a server), the form asks for them with the connection check: at once for
 * a saved entry, else once the administrator has filled in the connection.
 * Until they are there it shows only the connection itself.
 */
export function PluginConfigForm({
  schema,
  value,
  configuredSecrets = [],
  managedFields = NO_MANAGED_FIELDS,
  onSave,
  onRemove,
  onTest,
  isSaving = false,
  isTesting = false,
  onDraftChange,
  bare = false,
  idPrefix,
}: Props) {
  const t = useT();
  const inferredDescriptor = useMemo(() => adminFormForConfigSchema(schema), [schema]);
  const fields = inferredDescriptor?.fields ?? EMPTY_FIELDS;
  const supported = inferredDescriptor != null;
  const lockedKeys = Object.fromEntries(
    managedFields.map((key) => [key, t("web.admin.plugins.provisioning.managed")]),
  );
  const allFieldsManaged =
    fields.length > 0 && fields.every((field) => managedFields.includes(field.key));

  const descriptor = useMemo<PluginAdminForm>(
    () =>
      withSavedSecrets(
        inferredDescriptor ?? { fields },
        configuredSecrets,
        t("web.admin.plugins.configForm.savedSecretPlaceholder"),
      ),
    [configuredSecrets, fields, inferredDescriptor, t],
  );
  const fieldTypes = useMemo(() => parseFieldTypes(schema.json_schema), [schema.json_schema]);
  function stagedValue(draft: PluginConfigValue) {
    const result = buildSchemaValues(descriptor, draft, fieldTypes, SAVE_OPTIONS);
    for (const key of managedFields) delete result[key];
    return result;
  }
  const editableClears = (keys: Set<string>) =>
    Array.from(keys).filter((key) => !managedFields.includes(key));

  // By content: reading the plugin again, such as after another of its settings
  // was added, must not take back what is being edited here.
  const savedText = JSON.stringify(formValuesFromConfig(fields, value));
  const savedValues = useMemo(() => JSON.parse(savedText) as PluginConfigValue, [savedText]);
  const [values, setValues] = useState<PluginConfigValue>(savedValues);
  const [testResult, setTestResult] = useState<PluginConfigCheckResponse | null>(null);
  const [clearSecrets, setClearSecrets] = useState<Set<string>>(new Set());
  const [errors, setErrors] = useState(NO_ERRORS);
  const [choices, setChoices] = useState<PluginConfigCheckResponse["options"]>();

  const connectionKeys = useMemo(
    () =>
      new Set([
        ...(schema.destination_fields ?? []),
        ...fields.filter(isSecretField).map((field) => field.key),
      ]),
    [fields, schema.destination_fields],
  );
  const needsChoices =
    onTest !== undefined &&
    Boolean(schema.destination_fields?.length) &&
    fields.some((field) => field.dynamic_options);
  const [loadingSaved, setLoadingSaved] = useState(
    needsChoices && (Object.keys(value ?? {}).length > 0 || configuredSecrets.length > 0),
  );
  const waitingForChoices = needsChoices && choices === undefined;
  const hiddenKeys = waitingForChoices
    ? fields
        .map((field) => field.key)
        .filter((key) => !connectionKeys.has(key) && key !== schema.name_field)
    : undefined;
  // Counts connections: an answer about an earlier one is dropped.
  const connection = useRef(0);

  useEffect(() => {
    setValues(savedValues);
    setClearSecrets(new Set());
  }, [savedValues]);

  // A later release of ownership must not restore an edit or a secret clear.
  if (managedFields.some((key) => values[key] !== savedValues[key])) {
    setValues({
      ...values,
      ...Object.fromEntries(managedFields.map((key) => [key, savedValues[key]])),
    });
  }
  if (managedFields.some((key) => clearSecrets.has(key))) {
    setClearSecrets(new Set(editableClears(clearSecrets)));
  }

  function handleChange(next: PluginConfigValue) {
    setTestResult(null);
    const edited = Object.keys(next).filter((key) => next[key] !== values[key]);
    if (edited.some((key) => key in errors)) {
      setErrors(
        Object.fromEntries(Object.entries(errors).filter(([key]) => !edited.includes(key))),
      );
    }
    // Another server has other folders.
    if (edited.some((key) => connectionKeys.has(key))) {
      connection.current += 1;
      setChoices(undefined);
    }
    setValues(next);
    const updated = new Set(clearSecrets);
    for (const key of configuredSecrets) {
      const replacement = next[key];
      if (typeof replacement === "string" && replacement.trim() !== "") {
        updated.delete(key);
      }
    }
    setClearSecrets(updated);
    onDraftChange?.(schema.key, stagedValue(next), editableClears(updated));
  }

  function toggleClearSecret(key: string) {
    const updated = new Set(clearSecrets);
    if (updated.has(key)) updated.delete(key);
    else updated.add(key);
    setClearSecrets(updated);
    onDraftChange?.(schema.key, stagedValue(values), editableClears(updated));
  }

  async function check(): Promise<void> {
    if (!onTest) return;
    const asked = connection.current;
    let result: PluginConfigCheckResponse;
    try {
      result = await onTest(schema.key, stagedValue(values), editableClears(clearSecrets));
    } catch (error) {
      result = {
        success: false,
        message:
          error instanceof Error ? error.message : t("web.admin.plugins.configForm.checkFailed"),
      };
    }
    if (asked !== connection.current) return;
    setTestResult(result);
    setErrors(result.field_errors ?? NO_ERRORS);
    if (result.success || result.options) setChoices(result.options ?? {});
  }

  // The saved settings bring their choices along as the form opens.
  const loadSavedChoices = useEffectEvent(() => {
    if (loadingSaved) void check().finally(() => setLoadingSaved(false));
  });
  useEffect(() => loadSavedChoices(), []);

  async function handleTest() {
    // It answers for what is in the form now, not for what was saved.
    connection.current += 1;
    await check();
  }

  async function handleSave() {
    setErrors(NO_ERRORS);
    const refused = await onSave(schema.key, stagedValue(values), editableClears(clearSecrets));
    if (refused) setErrors(refused);
  }

  if (!supported) {
    return (
      <div className="space-y-2 rounded-md border border-amber-500/30 bg-amber-500/5 p-3">
        <Label>{schema.title || schema.key}</Label>
        <p className="text-muted-foreground text-sm">
          {t("web.admin.plugins.configForm.unsupportedSchema")}
        </p>
      </div>
    );
  }

  return (
    <fieldset
      disabled={isSaving || (isTesting && !loadingSaved)}
      className={bare ? "space-y-3" : "space-y-3 rounded-md border p-3"}
    >
      {bare ? null : (
        <div className="space-y-1">
          <Label>{schema.title || schema.key}</Label>
          {schema.description ? (
            <p className="text-muted-foreground text-xs">{schema.description}</p>
          ) : null}
        </div>
      )}

      <SchemaForm
        descriptor={descriptor}
        values={values}
        onChange={handleChange}
        idPrefix={idPrefix ?? schema.key}
        lockedKeys={lockedKeys}
        errors={errors}
        dynamicOptions={choices}
        hiddenKeys={hiddenKeys}
      />

      {onRemove ? null : (
        <SavedSecretsList
          fields={fields}
          savedSecrets={configuredSecrets}
          clearing={clearSecrets}
          locked={managedFields}
          onToggle={toggleClearSecret}
        />
      )}

      <div className="flex flex-wrap items-center gap-3">
        {onTest ? (
          <ConnectionCheckAction
            onClick={handleTest}
            result={testResult}
            isPending={isTesting}
            disabled={isSaving}
          />
        ) : null}
        {waitingForChoices ? null : (
          <Button
            size="sm"
            variant="outline"
            disabled={isSaving || isTesting || allFieldsManaged}
            onClick={() => void handleSave()}
          >
            {schema.admin_form?.submit_label || t("web.admin.plugins.configForm.save")}
          </Button>
        )}
        {onRemove ? (
          <Button size="sm" variant="ghost" className="text-destructive" onClick={onRemove}>
            {t("web.admin.plugins.configForm.remove")}
          </Button>
        ) : null}
      </div>
    </fieldset>
  );
}
