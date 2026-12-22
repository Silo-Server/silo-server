import { Children, isValidElement, type ReactNode } from "react";
import { cn } from "@/lib/utils";
import { numberText, useT } from "@/i18n";

export function SettingsScopeControl({
  showAllSettings,
  totalSettings,
  overrideCount,
  disabled,
  lockToAllSettings,
  onChange,
}: {
  showAllSettings: boolean;
  totalSettings: number;
  overrideCount: number;
  disabled: boolean;
  lockToAllSettings: boolean;
  onChange: (showAllSettings: boolean) => void;
}) {
  const t = useT();
  const canShowOverrides = !disabled && !lockToAllSettings;

  return (
    <div
      className={cn(
        "border-border/70 bg-background/40 inline-flex overflow-hidden rounded-md border",
        disabled && "opacity-40",
      )}
      title={
        disabled
          ? t("web.admin.devices.settingsScope.noProfile")
          : lockToAllSettings
            ? t("web.admin.devices.settingsScope.noOverrides")
            : undefined
      }
    >
      <button
        type="button"
        onClick={() => {
          if (!disabled) onChange(true);
        }}
        disabled={disabled}
        aria-pressed={showAllSettings}
        className={cn(
          "inline-flex items-center gap-1.5 px-2.5 py-1 text-[0.71875rem] transition-colors disabled:cursor-not-allowed",
          segmentClass(showAllSettings),
        )}
      >
        <span>{t("web.admin.devices.settingsScope.allSettings")}</span>
        <span className="text-muted-foreground font-mono text-[0.65625rem] tabular-nums">
          {numberText(totalSettings)}
        </span>
      </button>
      <button
        type="button"
        onClick={() => {
          if (canShowOverrides) onChange(false);
        }}
        disabled={!canShowOverrides}
        aria-pressed={!showAllSettings}
        className={cn(
          "border-border/60 inline-flex items-center gap-1.5 border-s px-2.5 py-1 text-[0.71875rem] transition-colors disabled:cursor-not-allowed disabled:opacity-50",
          segmentClass(!showAllSettings),
        )}
      >
        <span>{t("web.admin.devices.settingsScope.overrides")}</span>
        <span className="text-muted-foreground font-mono text-[0.65625rem] tabular-nums">
          {numberText(overrideCount)}
        </span>
      </button>
    </div>
  );
}

/**
 * A segment of the scope control. The chosen one carries a
 * foreground bar along its bottom edge: a fill alone sits within 1.5:1 of its
 * neighbours, and in high contrast every label is the same colour. Forced
 * colors drops the shadow, so there the label is underlined instead.
 */
function segmentClass(selected: boolean) {
  return selected
    ? "bg-surface-hover text-foreground shadow-[inset_0_-2px_0_var(--foreground)] forced-colors:underline forced-colors:decoration-2 forced-colors:underline-offset-2"
    : "text-muted-foreground hover:bg-surface-hover/40 hover:text-foreground";
}

/**
 * A wrapping row with a separator between its items. Each item carries the
 * separator before it, and the row starts one separator slot outside a
 * clipped box, so the separator that would lead a line is hidden and none
 * ends one. The slot has a fixed width so the offset always matches it; a
 * wider separator (the pseudo-locale's) is centred and clipped to the slot.
 * The padding and matching negative margin on the clip box keep a focus ring
 * at a line start visible. The admin user header lays out its meta line the
 * same way.
 */
export function SeparatedRow({
  separatorClassName,
  className,
  children,
}: {
  separatorClassName: string;
  className?: string;
  children: ReactNode;
}) {
  const t = useT();
  return (
    <div className={cn("-mx-1 min-w-0 overflow-x-clip px-1", className)}>
      <div className="-ms-5 flex flex-wrap items-baseline gap-y-1">
        {Children.toArray(children).map((child, i) => (
          <span
            key={isValidElement(child) ? child.key : i}
            className="inline-flex max-w-full min-w-0 items-baseline"
          >
            <span
              aria-hidden
              className={cn(
                "inline-flex w-5 shrink-0 justify-center overflow-hidden whitespace-nowrap",
                separatorClassName,
              )}
            >
              {t("web.admin.devices.separator")}
            </span>
            <span className="min-w-0 wrap-anywhere">{child}</span>
          </span>
        ))}
      </div>
    </div>
  );
}
