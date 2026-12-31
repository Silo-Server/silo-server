import { useState, type ReactNode } from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectSeparator,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { canonicalLanguageTag, getLanguageName } from "@/lib/languageNames";
import type { SettingOption } from "@/lib/languageOptions";
import { isImeComposing } from "@/lib/imeComposition";

const OTHER_VALUE = "__other__";

interface LanguageSelectProps {
  /** Raw select value, including any caller sentinel ("none", inherit, …). */
  value: string;
  /**
   * Receives either a caller sentinel from {@link children}, an option value,
   * or a free-typed BCP 47 tag committed through "Other…".
   */
  onValueChange: (value: string) => void;
  options: readonly SettingOption[];
  id?: string;
  disabled?: boolean;
  placeholder?: string;
  /** Class for the select trigger. */
  className?: string;
  /**
   * Whether the "Other…" free entry is offered. Callers pass false when the
   * value is constrained to an explicit permitted list, where a typed tag
   * would only be rejected on save.
   */
  allowOther?: boolean;
  "aria-label"?: string;
  "aria-describedby"?: string;
  /** Leading sentinel items ("Original language", "Inherit", …) as SelectItems. */
  children?: ReactNode;
}

/**
 * A language picker over the contract's advisory option floor.
 *
 * The floor deliberately stays a short authored list — the server no longer
 * scans the catalog for every audio and subtitle track language (that walk
 * took tens of seconds on large deployments). Because these settings are open
 * `language_tag` values, any language beyond the floor is reachable through
 * "Other…", which accepts a BCP 47 tag and previews the resolved language
 * name before committing. A stored off-floor value stays selectable because
 * the option builders always synthesize the current value into the list.
 */
export function LanguageSelect({
  value,
  onValueChange,
  options,
  id,
  disabled = false,
  placeholder,
  className,
  allowOther = true,
  "aria-label": ariaLabel,
  "aria-describedby": ariaDescribedBy,
  children,
}: LanguageSelectProps) {
  const t = useT();
  // 0 = closed. Each "Other…" counts up, so picking it again starts an empty entry.
  const [entry, setEntry] = useState(0);

  return (
    <div className="w-full min-w-0 space-y-2">
      <Select
        value={value}
        disabled={disabled}
        onValueChange={(next) => {
          if (next === OTHER_VALUE) {
            // Keep the current selection; the free entry commits separately.
            setEntry((count) => count + 1);
            return;
          }
          setEntry(0);
          onValueChange(next);
        }}
      >
        <SelectTrigger
          id={id}
          aria-label={ariaLabel}
          aria-describedby={ariaDescribedBy}
          className={className}
          disabled={disabled}
        >
          <SelectValue placeholder={placeholder} />
        </SelectTrigger>
        <SelectContent>
          {children}
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {option.label}
            </SelectItem>
          ))}
          {allowOther && (
            <>
              <SelectSeparator />
              <SelectItem value={OTHER_VALUE}>
                {t("web.settings.languageSelect.otherChoice")}
              </SelectItem>
            </>
          )}
        </SelectContent>
      </Select>

      {entry > 0 && (
        <LanguageCodeEntry
          key={entry}
          disabled={disabled}
          onCommit={(tag) => {
            onValueChange(tag);
            setEntry(0);
          }}
          onCancel={() => setEntry(0)}
        />
      )}
    </div>
  );
}

/** Free entry of a BCP 47 tag, naming the language it resolves to. */
export function LanguageCodeEntry({
  disabled = false,
  onCommit,
  onCancel,
}: {
  disabled?: boolean;
  onCommit: (tag: string) => void;
  onCancel: () => void;
}) {
  const t = useT();
  const [draft, setDraft] = useState("");
  const trimmed = draft.trim();
  const tag = trimmed ? canonicalLanguageTag(trimmed) : null;
  const invalid = trimmed.length > 0 && tag === null;
  const commit = () => {
    if (tag) onCommit(trimmed);
  };

  return (
    <div className="space-y-1">
      <div className="flex items-center gap-2">
        <Input
          autoFocus
          value={draft}
          disabled={disabled}
          placeholder={t("web.settings.languageSelect.codePlaceholder")}
          aria-label={t("web.settings.languageSelect.codeLabel")}
          aria-invalid={invalid || undefined}
          className="h-9 flex-1"
          onChange={(event) => setDraft(event.target.value)}
          onKeyDown={(event) => {
            if (isImeComposing(event)) return;
            if (event.key === "Enter") {
              event.preventDefault();
              commit();
            } else if (event.key === "Escape") {
              event.preventDefault();
              onCancel();
            }
          }}
        />
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-9"
          disabled={disabled || !tag}
          onClick={commit}
        >
          {t("web.settings.languageSelect.use")}
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="h-9"
          disabled={disabled}
          onClick={onCancel}
        >
          {t("common.cancel")}
        </Button>
      </div>
      <p
        className="text-muted-foreground text-xs leading-tight"
        role={invalid ? "alert" : undefined}
      >
        {invalid
          ? t("web.settings.languageSelect.invalid")
          : tag
            ? getLanguageName(trimmed)
            : t("web.settings.languageSelect.hint")}
      </p>
    </div>
  );
}
