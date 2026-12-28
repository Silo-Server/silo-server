import { X } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";

export interface Choice {
  value: string;
  label: string;
}

/** An inline error under a field, announced when it appears. */
export function FieldError({ children }: { children?: string }) {
  if (!children) return null;
  return (
    <p role="alert" className="text-destructive text-xs">
      {children}
    </p>
  );
}

/**
 * The chosen values of a list (genres, languages, accounts) as removable
 * chips, and one select to add another.
 */
export function ValuePicker({
  addLabel,
  options,
  selected,
  onChange,
  labelOf,
  disabled,
  unavailableHint,
  hideAdd = false,
}: {
  addLabel: string;
  options: readonly Choice[];
  selected: readonly string[];
  onChange: (next: string[]) => void;
  labelOf?: (value: string) => string;
  disabled?: boolean;
  /** Why there is nothing to pick from; shown in place of the select. Chosen values stay. */
  unavailableHint?: string;
  /** Shows only the chips; the caller offers its own way to add. */
  hideAdd?: boolean;
}) {
  const t = useT();
  const nameOf = (value: string) =>
    labelOf?.(value) ?? options.find((option) => option.value === value)?.label ?? value;
  const available = options.filter((option) => !selected.includes(option.value));
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-1.5">
      {selected.length > 0 ? (
        <ul className="contents list-none">
          {selected.map((value) => (
            <li
              key={value}
              className="border-border bg-accent/60 inline-flex items-center gap-1 rounded-md border py-0.5 ps-2 pe-0.5 text-xs"
            >
              {nameOf(value)}
              <Button
                type="button"
                size="icon-xs"
                variant="ghost"
                aria-label={t("web.admin.settings.requests.destination.removeValue", {
                  value: nameOf(value),
                })}
                onClick={() => onChange(selected.filter((entry) => entry !== value))}
              >
                <X />
              </Button>
            </li>
          ))}
        </ul>
      ) : null}
      {hideAdd ? null : unavailableHint ? (
        <p className="text-muted-foreground text-xs">{unavailableHint}</p>
      ) : (
        <Select
          value=""
          onValueChange={(value) => {
            if (value) onChange([...selected, value]);
          }}
          disabled={disabled || available.length === 0}
        >
          <SelectTrigger aria-label={addLabel} size="sm" className="w-auto min-w-32 text-xs">
            <SelectValue placeholder={addLabel} />
          </SelectTrigger>
          <SelectContent>
            {available.map((option) => (
              <SelectItem key={option.value} value={option.value}>
                {option.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    </div>
  );
}
