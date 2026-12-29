import type { ReactNode } from "react";

import { Label } from "@/components/ui/label";

import { settingDescriptionId } from "./settingDescriptionId";

// Widens a switch's hit area to 44px on a phone without changing how it looks.
export const SWITCH_TOUCH_TARGET =
  "relative max-sm:after:absolute max-sm:after:-inset-x-2 max-sm:after:-inset-y-3.5";

export function SettingCard({
  htmlFor,
  title,
  description,
  children,
  footer,
}: {
  htmlFor?: string;
  title: string;
  description: string;
  children: ReactNode;
  footer?: ReactNode;
}) {
  return (
    <div data-slot="setting-card" className="border-border bg-surface rounded-xl border p-3.5">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <Label htmlFor={htmlFor}>{title}</Label>
          <p
            id={htmlFor && settingDescriptionId(htmlFor)}
            className="text-muted-foreground text-xs leading-relaxed"
          >
            {description}
          </p>
          {footer}
        </div>
        {children}
      </div>
    </div>
  );
}
