import { useId, type ReactNode } from "react";

import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { SWITCH_ROW_TEXT } from "./ProfileEditorDialog.model";

/** A profile editor card: a labelled switch with a hint, and what it controls below it. */
export function ProfileSwitchCard({
  label,
  hint,
  checked,
  onCheckedChange,
  children,
}: {
  label: string;
  hint: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
  children?: ReactNode;
}) {
  const switchId = useId();
  const hintId = useId();
  return (
    <div className="border-border space-y-3 rounded-md border px-3 py-2">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className={SWITCH_ROW_TEXT}>
          <Label htmlFor={switchId}>{label}</Label>
          <p id={hintId} className="text-muted-foreground text-xs">
            {hint}
          </p>
        </div>
        <Switch
          id={switchId}
          aria-describedby={hintId}
          checked={checked}
          onCheckedChange={onCheckedChange}
        />
      </div>
      {children}
    </div>
  );
}
