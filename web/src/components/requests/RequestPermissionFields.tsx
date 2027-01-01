import { useId, type ReactNode } from "react";
import { Badge } from "@/components/ui/badge";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import {
  canInherit,
  formatPermissionLevel,
  type PermissionDraft,
  type PermissionDrafts,
  type PermissionErrors,
  type PermissionLevel,
  type PermissionLimitMode,
  type PermissionRow,
  type PermissionScopeKind,
} from "@/lib/requestPermissions";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { useMediaTypeText, usePermissionText } from "./permissionText";

const LEVELS: Record<PermissionScopeKind, PermissionLevel[]> = {
  server: ["inherit", "off", "approval", "allowed"],
  group: ["inherit", "off", "approval", "allowed"],
  account: ["inherit", "off", "approval", "allowed"],
  // A profile can only narrow what its account holds.
  profile: ["inherit", "approval", "off"],
};
const LIMITS: Record<PermissionScopeKind, PermissionLimitMode[]> = {
  server: ["inherit", "unlimited", "custom"],
  group: ["inherit", "unlimited", "custom"],
  account: ["inherit", "unlimited", "custom"],
  profile: ["inherit", "custom"],
};

export interface RequestPermissionFieldsProps {
  rows: readonly PermissionRow[];
  scope: PermissionScopeKind;
  draft: PermissionDrafts;
  onChange: (key: string, draft: PermissionDraft) => void;
  errors: Record<string, PermissionErrors>;
  /** The inherit option, such as "Use server default". For the server only the basic permission has it. */
  inheritLabel?: string;
  /** What a row that inherits resolves to, shown under it. */
  inherited?: (row: PermissionRow) => { level: string; limit: string } | undefined;
  /** Shown instead of a row's controls, when nothing there can be set. */
  fixed?: (row: PermissionRow) => string | undefined;
  /** Keys of rows to mark as new. */
  added?: ReadonlySet<string>;
  /** False hides the limits, for an administrator's account, which none caps. */
  showLimits?: boolean;
  disabled?: boolean;
}

/**
 * Who may use what a request plugin adds: a level for each permission, movies
 * and series apart, and a limit over a number of days where one applies.
 */
export function RequestPermissionFields({ rows, ...rest }: RequestPermissionFieldsProps) {
  const text = usePermissionText();
  const permissions = [...new Set(rows.map((row) => row.permission))];
  return (
    <div className="divide-border/60 @container divide-y">
      {permissions.map((permission) => {
        const { name, description } = text(permission);
        return (
          <fieldset key={permission.key} className="min-w-0 space-y-3 py-4 first:pt-0 last:pb-0">
            <legend className="contents">
              <span dir="auto" className="block text-sm font-medium wrap-anywhere">
                {name}
              </span>
            </legend>
            {description ? (
              <p dir="auto" className="text-muted-foreground !mt-0.5 text-xs wrap-anywhere">
                {description}
              </p>
            ) : null}
            {rows
              .filter((row) => row.permission === permission)
              .map((row) => (
                <PermissionRowFields key={row.key} row={row} name={name} {...rest} />
              ))}
          </fieldset>
        );
      })}
    </div>
  );
}

function PermissionRowFields({
  row,
  name,
  scope,
  draft: drafts,
  onChange,
  errors: allErrors,
  inheritLabel,
  inherited,
  fixed,
  added,
  showLimits = true,
  disabled,
}: Omit<RequestPermissionFieldsProps, "rows"> & { row: PermissionRow; name: string }) {
  const t = useT();
  const id = useId();
  const media = useMediaTypeText()(row.mediaType);
  const draft = drafts[row.key];
  if (!draft) return null;
  const fixedText = fixed?.(row);
  const offered = (choice: PermissionLevel | PermissionLimitMode) =>
    (choice !== "inherit" || canInherit(row, scope)) && (choice !== "approval" || row.graded);
  const levels = LEVELS[scope].filter(offered);
  const limits = LIMITS[scope].filter(offered);
  const hint = inherited?.(row);
  const levelHint = draft.level === "inherit" ? hint?.level : undefined;
  const limitHint = draft.limit === "inherit" ? hint?.limit : undefined;
  const errors = draft.limit === "custom" ? allErrors[row.key] : undefined;
  const change = (part: Partial<PermissionDraft>) => onChange(row.key, { ...draft, ...part });
  // "Off" hides the limit, so one that is half filled in must not hold up a save.
  const changeLevel = (level: PermissionLevel) =>
    change(
      level === "off" && errors
        ? { level, limit: limits[0]!, maxRequests: "", windowDays: "" }
        : { level },
    );

  return (
    <div
      role="group"
      aria-label={t("web.requests.permissions.rowLabel", { permission: name, media })}
      className="grid gap-x-4 gap-y-2 @sm:grid-cols-2 @md:grid-cols-[7rem_minmax(0,1fr)_minmax(0,1fr)]"
    >
      <p className="flex flex-wrap items-center gap-2 self-start text-sm @sm:col-span-2 @md:col-span-1 @md:min-h-9">
        <span dir="auto" className="min-w-0 wrap-anywhere">
          {media}
        </span>
        {added?.has(row.key) ? (
          <Badge variant="secondary">{t("web.requests.permissions.new")}</Badge>
        ) : null}
      </p>
      {fixedText !== undefined ? (
        <p className="text-muted-foreground flex items-center text-sm @sm:col-span-2">
          {fixedText}
        </p>
      ) : (
        <>
          <Choice
            id={`${id}-level`}
            label={t("web.requests.permissions.access")}
            value={draft.level}
            options={levels.map((level) => ({
              value: level,
              label: level === "inherit" ? (inheritLabel ?? "") : formatPermissionLevel(level),
            }))}
            onChange={(level) => changeLevel(level as PermissionLevel)}
            hint={levelHint}
            disabled={disabled}
          />
          {row.graded && showLimits && draft.level !== "off" ? (
            <Choice
              id={`${id}-limit`}
              label={t("web.requests.permissions.limit")}
              value={draft.limit}
              options={limits.map((mode) => ({
                value: mode,
                label:
                  mode === "inherit"
                    ? (inheritLabel ?? "")
                    : mode === "custom"
                      ? t("web.requests.permissions.limitCustom")
                      : t("web.requests.permissions.limitNone"),
              }))}
              onChange={(limit) => change({ limit: limit as PermissionLimitMode })}
              hint={limitHint}
              disabled={disabled}
            >
              {draft.limit === "custom" ? (
                <CustomLimit
                  id={id}
                  draft={draft}
                  errors={errors}
                  onChange={change}
                  disabled={disabled}
                />
              ) : null}
            </Choice>
          ) : null}
        </>
      )}
    </div>
  );
}

function Choice({
  id,
  label,
  value,
  options,
  onChange,
  hint,
  disabled,
  children,
}: {
  id: string;
  label: string;
  value: string;
  options: { value: string; label: string }[];
  onChange: (value: string) => void;
  hint?: string;
  disabled?: boolean;
  children?: ReactNode;
}) {
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id} className="sr-only">
        {label}
      </Label>
      <Select value={value} onValueChange={onChange} disabled={disabled}>
        <SelectTrigger
          id={id}
          className="w-full py-1.5 text-start whitespace-normal data-[size=default]:h-auto data-[size=default]:min-h-9 *:data-[slot=select-value]:line-clamp-none"
          aria-describedby={hint ? `${id}-hint` : undefined}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent className={TOUCH_TARGETS}>
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {option.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {hint ? (
        <p id={`${id}-hint`} className="text-muted-foreground text-xs wrap-anywhere">
          {hint}
        </p>
      ) : null}
      {children}
    </div>
  );
}

function CustomLimit({
  id,
  draft,
  errors,
  onChange,
  disabled,
}: {
  id: string;
  draft: PermissionDraft;
  errors: PermissionErrors | undefined;
  onChange: (part: Partial<PermissionDraft>) => void;
  disabled?: boolean;
}) {
  const t = useT();
  const number = (
    field: "maxRequests" | "windowDays",
    label: string,
    min: number,
    error: string | undefined,
  ) => (
    <>
      <Label htmlFor={`${id}-${field}`} className="sr-only">
        {label}
      </Label>
      <Input
        id={`${id}-${field}`}
        type="number"
        inputMode="numeric"
        min={min}
        step={1}
        className="w-20"
        value={draft[field]}
        onChange={(event) => onChange({ [field]: event.target.value })}
        aria-invalid={error ? true : undefined}
        aria-describedby={error ? `${id}-${field}-error` : undefined}
        disabled={disabled}
      />
    </>
  );
  const error = (field: "maxRequests" | "windowDays") =>
    errors?.[field] ? (
      <p id={`${id}-${field}-error`} className="text-destructive text-xs">
        {errors[field]}
      </p>
    ) : null;
  return (
    <>
      <div className="flex flex-wrap items-center gap-2 text-sm">
        {t("web.requests.permissions.customLimit", {
          max: () =>
            number("maxRequests", t("web.requests.permissions.max"), 0, errors?.maxRequests),
          window: () =>
            number("windowDays", t("web.requests.permissions.days"), 1, errors?.windowDays),
          unit: (chunks) => <span className="text-muted-foreground">{chunks}</span>,
        })}
      </div>
      {error("maxRequests")}
      {error("windowDays")}
    </>
  );
}
