import { useId } from "react";

import { Switch } from "@/components/ui/switch";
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
}
