import type { ReactNode } from "react";

import { useT } from "@/i18n";
import { SettingField } from "./SettingField";

/** A text model's reasoning level; "" is the model's own default. */
export function ReasoningLevelField({
  value,
  levels,
  description,
  restartRequired,
  onChange,
}: {
  value: string;
  /** Levels the model supports. A saved one that is not listed stays in view, marked unsupported. */
  levels: string[];
  description?: ReactNode;
  restartRequired?: boolean;
  onChange: (value: string) => void;
}) {
  const t = useT();
  return (
    <SettingField
      label={t("web.admin.settings.ai.text.reasoningLevel")}
      type="select"
      value={value || "default"}
      description={description}
      onChange={(next) => onChange(next === "default" ? "" : next)}
      restartRequired={restartRequired}
      options={[
        { value: "default", label: t("web.admin.settings.ai.text.reasoningDefault") },
        ...levels.map((level) => ({
          value: level,
          label: t("web.admin.settings.ai.text.reasoningOption", {
            level,
            fallback: level.charAt(0).toUpperCase() + level.slice(1),
          }),
        })),
        ...(value && !levels.includes(value)
          ? [
              {
                value,
                label: t("web.admin.settings.ai.text.reasoningUnsupported", { level: value }),
                disabled: true,
              },
            ]
          : []),
      ]}
    />
  );
}

/** A text model's OpenAI service tier; "" is the OpenAI project's default. */
export function ServiceTierField({
  value,
  savedValue,
  tiers,
  dirty,
  onChange,
}: {
  value: string;
  savedValue: string;
  tiers: string[];
  dirty?: boolean;
  onChange: (value: string) => void;
}) {
  const t = useT();
  // A kept tier may not be one the current model lists, and the list is empty
  // while capabilities load or after they fail; Default and the saved tier are
  // always offered so the kept edit can still be set back.
  const options = [...new Set(["default", ...tiers, savedValue || "default", value || "default"])];
  return (
    <SettingField
      label={t("web.admin.settings.ai.text.serviceTier")}
      dirty={dirty}
      type="select"
      value={value || "default"}
      description={t("web.admin.settings.ai.text.serviceTierDescription")}
      onChange={(next) => onChange(next === "default" ? "" : next)}
      options={options.map((tier) => ({
        value: tier,
        label: t("web.admin.settings.ai.text.serviceTierOption", { tier }),
      }))}
    />
  );
}
