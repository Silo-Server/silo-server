import { Plus, Trash2 } from "lucide-react";
import { useId, useLayoutEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { joinAddressRows, splitAddressList } from "./addressList";
import { SETTINGS_BUTTON } from "./SettingField";

/** The most entries a list setting holds; the server refuses more. */
const MAX_ROWS = 8;

const INPUT_CLASS = "border-muted-foreground/25 h-11 flex-1 font-mono sm:h-9";
const REMOVE_CLASS = "text-muted-foreground hover:text-destructive size-11 shrink-0 sm:size-9";
const ADD_CLASS = "h-11 sm:h-8";

interface Row {
  /** Stable across edits, so a row keeps its input and its focus while its text changes. */
  id: number;
  text: string;
}

let lastRowId = 0;

function newRow(text: string): Row {
  lastRowId += 1;
  return { id: lastRowId, text };
}

function rowsOf(value: string): Row[] {
  return splitAddressList(value).map((text) => newRow(text));
}

/** Where focus goes after the next render: a row's input, or the Add button. */
type FocusTarget = number | "add";

export interface AddressListFieldProps {
  /** The list's name; the accessible name of each entry builds on it. */
  label: string;
  description: string;
  /** The Add button's text. */
  addLabel: string;
  /** An untranslated sample entry shown in an empty input. */
  placeholder: string;
  /** The form's value for the setting: the entries joined with commas. */
  value: string;
  onChange: (value: string) => void;
  /** The setting has an unsaved edit; drive it from `form.isDirty(key)`. */
  dirty?: boolean;
  disabled?: boolean;
}

/**
 * A row editor over one comma-separated setting: one input per entry, Remove per row, Add at the
 * end. The rows are the draft. An edit stages the entries joined with commas, and the rows
 * rebuild from the form's value only when that value is not the one this editor last staged:
 * another administrator's change, a Discard, or a save whose canonical value differs. A value
 * typed back to the saved text keeps the row being typed in.
 */
export function AddressListField({
  label,
  description,
  addLabel,
  placeholder,
  value,
  onChange,
  dirty = false,
  disabled = false,
}: AddressListFieldProps) {
  const t = useT();
  const baseId = useId();
  const labelId = `${baseId}-label`;
  const descriptionId = `${baseId}-description`;
  const [draft, setDraft] = useState(() => ({ rows: rowsOf(value), staged: value }));
  const inputs = useRef(new Map<number, HTMLInputElement>());
  const addButton = useRef<HTMLButtonElement>(null);
  const focusTarget = useRef<FocusTarget | null>(null);

  // Rows rebuild during the render that sees a value this editor did not stage, so a rebuilt
  // list never shows for a frame with the old rows.
  if (value !== draft.staged) setDraft({ rows: rowsOf(value), staged: value });

  useLayoutEffect(() => {
    const target = focusTarget.current;
    if (target === null) return;
    focusTarget.current = null;
    if (target === "add") addButton.current?.focus();
    else inputs.current.get(target)?.focus();
  });

  function edit(rows: Row[]) {
    const staged = joinAddressRows(rows.map((row) => row.text));
    setDraft({ rows, staged });
    if (staged !== draft.staged) onChange(staged);
  }

  /** A comma ends an entry: the text after it moves to new rows below, one entry per row. */
  function change(id: number, text: string) {
    const [first = "", ...rest] = text.split(",");
    const added = rest.map((piece) => newRow(piece.trimStart()));
    if (added.length > 0) focusTarget.current = added[added.length - 1]!.id;
    edit(draft.rows.flatMap((r) => (r.id === id ? [{ id, text: first }, ...added] : [r])));
  }

  function add() {
    const row = newRow("");
    focusTarget.current = row.id;
    edit([...draft.rows, row]);
  }

  function remove(index: number) {
    const neighbour = draft.rows[index + 1] ?? draft.rows[index - 1];
    focusTarget.current = neighbour ? neighbour.id : "add";
    edit(draft.rows.filter((_, i) => i !== index));
  }

  return (
    <div className="settings-field-row border-border/60 relative flex flex-col gap-3 border-b py-3.5 last:border-b-0">
      <div className="min-w-0 sm:max-w-[520px]">
        <span className="flex min-w-0 items-start gap-2">
          {dirty ? (
            <span className="flex h-5 shrink-0 items-center">
              <span
                className="size-1.5 rounded-full bg-[var(--settings-accent)]"
                title={t("web.admin.settings.fields.unsavedChange")}
              />
            </span>
          ) : null}
          <span id={labelId} className="text-sm font-medium">
            {label}
          </span>
        </span>
        <p
          id={descriptionId}
          className="text-muted-foreground mt-1 text-[0.8125rem] leading-relaxed text-pretty"
        >
          {description}
        </p>
      </div>
      <div
        role="group"
        aria-labelledby={labelId}
        aria-describedby={descriptionId}
        className="space-y-2"
      >
        {draft.rows.map((row, index) => {
          const inputId = `${baseId}-${row.id}`;
          return (
            <div key={row.id} className="flex items-center gap-1.5">
              <Input
                id={inputId}
                ref={(element) => {
                  if (element) inputs.current.set(row.id, element);
                  else inputs.current.delete(row.id);
                }}
                dir="ltr"
                className={INPUT_CLASS}
                aria-label={t("web.admin.settings.network.direct.addressList.entryLabel", {
                  list: label,
                  index: index + 1,
                })}
                placeholder={placeholder}
                value={row.text}
                disabled={disabled}
                onChange={(event) => change(row.id, event.target.value)}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className={REMOVE_CLASS}
                title={t("web.admin.settings.network.direct.addressList.remove")}
                aria-label={t("web.admin.settings.network.direct.addressList.remove")}
                aria-describedby={inputId}
                disabled={disabled}
                onClick={() => remove(index)}
              >
                <Trash2 className="size-3.5" aria-hidden="true" />
              </Button>
            </div>
          );
        })}
        <Button
          ref={addButton}
          type="button"
          variant="outline"
          size="sm"
          className={cn(SETTINGS_BUTTON, ADD_CLASS)}
          disabled={disabled || draft.rows.length >= MAX_ROWS}
          onClick={add}
        >
          <Plus aria-hidden="true" />
          {addLabel}
        </Button>
      </div>
    </div>
  );
}
