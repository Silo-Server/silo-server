import type {
  PluginAdminForm,
  PluginAdminFormField,
  PluginConfigSchema,
  PluginInstallation,
} from "@/api/types";

export function humanizeConfigKey(value: string) {
  return value
    .split("_")
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

export function adminFormForConfigSchema(schema: PluginConfigSchema): PluginAdminForm | null {
  const explicitFields = schema.admin_form?.fields ?? [];
  try {
    const parsed = JSON.parse(schema.json_schema) as {
      type?: string;
      required?: string[];
      properties?: Record<
        string,
        {
          type?: string;
          title?: string;
          description?: string;
          writeOnly?: boolean;
          format?: string;
          default?: unknown;
        }
      >;
    };
    if (parsed.type !== "object" || !parsed.properties) {
      return explicitFields.length > 0 ? schema.admin_form! : null;
    }

    const inferredFields = Object.entries(parsed.properties).map(
      ([key, property]): PluginAdminFormField | null => {
        const propertyType = property.type;
        if (!propertyType || !["string", "number", "integer", "boolean"].includes(propertyType)) {
          return null;
        }
        const secret = property.writeOnly === true || property.format === "password";
        const control =
          propertyType === "boolean"
            ? "SWITCH"
            : propertyType === "number" || propertyType === "integer"
              ? "NUMBER"
              : secret
                ? "PASSWORD"
                : "TEXT";
        return {
          key,
          label: property.title || humanizeConfigKey(key),
          description: property.description,
          control,
          placeholder: "",
          required: parsed.required?.includes(key) ?? false,
          secret,
          multiline: false,
          default_value:
            typeof property.default === "string" ||
            typeof property.default === "number" ||
            typeof property.default === "boolean"
              ? property.default
              : undefined,
          options: [],
          rows: 0,
        };
      },
    );

    if (explicitFields.length > 0) {
      const explicitKeys = new Set(explicitFields.map((field) => field.key));
      const sensitiveKeys = new Set(
        Object.entries(parsed.properties)
          .filter(([, property]) => property.writeOnly === true || property.format === "password")
          .map(([key]) => key),
      );
      return {
        ...schema.admin_form,
        fields: [
          ...explicitFields.map((field) =>
            sensitiveKeys.has(field.key) ? { ...field, secret: true } : field,
          ),
          ...inferredFields.filter(
            (field): field is PluginAdminFormField => field != null && !explicitKeys.has(field.key),
          ),
        ],
      };
    }

    if (inferredFields.some((field) => field == null)) return null;

    return {
      ...schema.admin_form,
      fields: inferredFields.filter((field): field is PluginAdminFormField => field != null),
    };
  } catch {
    return explicitFields.length > 0 ? schema.admin_form! : null;
  }
}

function defaultValueForField(field: PluginAdminFormField): string | boolean {
  if (typeof field.default_value === "boolean" || typeof field.default_value === "string") {
    return field.default_value;
  }
  if (typeof field.default_value === "number") return String(field.default_value);
  return field.control === "SWITCH" ? false : "";
}

/**
 * A form field's value from a saved config entry: numbers as text, a
 * multi-select's saved list as is, else its default.
 */
export function formValueForField(
  field: PluginAdminFormField,
  saved?: Record<string, unknown>,
): string | boolean | unknown[] {
  const raw = saved?.[field.key];
  if (typeof raw === "boolean" || typeof raw === "string") return raw;
  if (field.control === "MULTI_SELECT" && Array.isArray(raw)) return raw;
  if (typeof raw === "number") return String(raw);
  return defaultValueForField(field);
}

/** Form values for every field of a config entry, as the admin forms edit them. */
export function formValuesFromConfig(
  fields: readonly PluginAdminFormField[],
  saved?: Record<string, unknown>,
): Record<string, unknown> {
  return Object.fromEntries(fields.map((field) => [field.key, formValueForField(field, saved)]));
}

export function configTitle(schema: PluginConfigSchema): string {
  return schema.title?.trim() || humanizeConfigKey(schema.key);
}

/** What is saved for one of a plugin's settings, without its secrets. */
export function savedEntry(installation: PluginInstallation, key: string) {
  return installation.global_configs?.find((entry) => entry.key === key);
}

/** Whether anything is saved for one of a plugin's settings. */
export function isConfigured(installation: PluginInstallation, key: string): boolean {
  const saved = savedEntry(installation, key);
  return Object.keys(saved?.value ?? {}).length > 0 || Boolean(saved?.configured_secrets?.length);
}

/** What is saved of a setting there can be several of, each with the name it goes by. */
export function repeatedEntries(installation: PluginInstallation, schema: PluginConfigSchema) {
  return (installation.global_configs ?? [])
    .filter((entry) => entry.key.startsWith(`${schema.key}/`))
    .map((entry) => {
      const name = schema.name_field ? entry.value?.[schema.name_field] : undefined;
      return {
        key: entry.key,
        name: typeof name === "string" && name.trim() ? name.trim() : configTitle(schema),
      };
    });
}
