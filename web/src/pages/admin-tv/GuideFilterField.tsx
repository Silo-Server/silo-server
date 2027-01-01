import { useId } from "react";

import { Switch } from "@/components/ui/switch";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { useT } from "@/i18n";

export function GuideFilterField({
  defaultVisible,
  onChange,
  disabled,
}: {
  defaultVisible: boolean;
  onChange: (visible: boolean) => void;
  disabled: boolean;
}) {
  const t = useT();
  const visibilityId = useId();
  const active = useLiveAccessActive();
  if (active)
    return (
      <div className="border-border flex items-center justify-between gap-4 rounded-lg border px-3 py-2.5">
        <div className="min-w-0">
          <label htmlFor={visibilityId} className="text-sm font-medium">
            {t("web.admin.tv.liveAccess.collection.filter")}
          </label>
          <p id={`${visibilityId}-help`} className="text-muted-foreground text-xs">
            {t("web.admin.tv.liveAccess.collection.filterHelp")}
          </p>
        </div>
        <Switch
          id={visibilityId}
          checked={defaultVisible}
          disabled={disabled}
          aria-describedby={`${visibilityId}-help`}
          onCheckedChange={onChange}
        />
      </div>
    );
  const choices = [
    {
      value: true,
      label: t("web.admin.tv.collections.filter.show"),
      help: t("web.admin.tv.collections.filter.showHelp"),
    },
    {
      value: false,
      label: t("web.admin.tv.collections.create.visibility.grantedOnly"),
      help: t("web.admin.tv.collections.filter.grantedHelp"),
    },
  ];
  return (
    <fieldset className="space-y-2" disabled={disabled}>
      <legend className="text-sm font-medium">{t("web.admin.tv.collections.filter.title")}</legend>
      <p className="text-muted-foreground text-xs">{t("web.admin.tv.collections.filter.help")}</p>
      {choices.map((choice, index) => (
        <label key={String(choice.value)} className="flex items-start gap-2.5 text-sm">
          <input
            type="radio"
            name={visibilityId}
            className="accent-primary mt-0.5 size-4 shrink-0"
            checked={defaultVisible === choice.value}
            // Named by its label alone; the sentence under it is its description.
            aria-labelledby={`${visibilityId}-${index}-label`}
            aria-describedby={`${visibilityId}-${index}`}
            onChange={() => onChange(choice.value)}
          />
          <span className="min-w-0">
            <span id={`${visibilityId}-${index}-label`} className="font-medium">
              {choice.label}
            </span>
            <span id={`${visibilityId}-${index}`} className="text-muted-foreground block text-xs">
              {choice.help}
            </span>
          </span>
        </label>
      ))}
    </fieldset>
  );
}
