import type { ReactNode } from "react";
import type { RequestSystemField } from "@/api/requestSystem";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { useT } from "@/i18n";
import {
  isInputField,
  type RequestFieldValue,
  type RequestFormValues,
  type RequestInputField,
} from "@/lib/requestForm";
import { cn } from "@/lib/utils";

/** Marks a field's box, to find its first control when it has an error. */
export const REQUEST_FIELD_ATTRIBUTE = "data-request-field";

interface RequestFormFieldsProps {
  /** Unique on the page; the fields' DOM ids start with it. */
  id: string;
  fields: RequestSystemField[];
  values: RequestFormValues;
  /** What is wrong with a field's value, by field id. */
  errors: Record<string, string>;
  disabled?: boolean;
  onChange: (field: RequestInputField, value: RequestFieldValue) => void;
  /** A text field was left after a change; other fields report every change as final. */
  onTextDone: (field: RequestInputField) => void;
}

/**
 * The fields of a form a request plugin sends. Every text is the plugin's own
 * and is shown as plain text.
 */
export function RequestFormFields({ id, fields, ...rest }: RequestFormFieldsProps) {
  return (
    <div className="grid gap-5">
      {fields.map((field, index) =>
        isInputField(field) ? (
          <InputField key={field.id} id={`${id}-${index}`} field={field} {...rest} />
        ) : (
          <div key={field.id} className="grid gap-1 text-sm">
            <p dir="auto" className="wrap-anywhere">
              {field.label}
            </p>
            {field.help ? <Help>{field.help}</Help> : null}
          </div>
        ),
      )}
    </div>
  );
}

function Help({ id, children }: { id?: string; children: ReactNode }) {
  return (
    <p id={id} dir="auto" className="text-muted-foreground text-xs leading-relaxed wrap-anywhere">
      {children}
    </p>
  );
}

function InputField({
  id,
  field,
  values,
  errors,
  disabled,
  onChange,
  onTextDone,
}: Omit<RequestFormFieldsProps, "fields"> & { field: RequestInputField }) {
  const t = useT();
  const options = field.options ?? [];
  const chooses = field.type === "select" || field.type === "multiselect";
  const nothingToChoose =
    chooses && field.required && options.every((option) => option.disabled_reason);
  const error = nothingToChoose ? t("web.requests.system.noOptions") : errors[field.id];
  const labelID = `${id}-label`;
  const helpID = `${id}-help`;
  const errorID = `${id}-error`;
  const describedBy =
    [field.help ? helpID : "", error ? errorID : ""].filter(Boolean).join(" ") || undefined;
  const value = values[field.id];
  const shared = {
    id,
    disabled,
    "aria-describedby": describedBy,
    "aria-invalid": error ? true : undefined,
  };

  const label = (
    <span className="flex flex-wrap items-baseline gap-x-2">
      <span dir="auto" className="font-medium wrap-anywhere">
        {field.label}
      </span>
      {field.required && field.type !== "toggle" ? (
        <span className="text-muted-foreground text-xs">{t("web.requests.system.required")}</span>
      ) : null}
    </span>
  );
  const notes = (
    <>
      {field.help ? <Help id={helpID}>{field.help}</Help> : null}
      {error ? (
        <p id={errorID} dir="auto" className="text-destructive text-xs font-medium wrap-anywhere">
          {error}
        </p>
      ) : null}
    </>
  );

  if (field.type === "toggle") {
    return (
      <div {...{ [REQUEST_FIELD_ATTRIBUTE]: field.id }} className="grid gap-1.5 text-sm">
        <label htmlFor={id} className="flex min-h-6 items-center justify-between gap-4">
          {label}
          <Switch
            {...shared}
            checked={value === true}
            onCheckedChange={(on) => onChange(field, on)}
          />
        </label>
        {notes}
      </div>
    );
  }

  if (field.type === "multiselect") {
    const chosen = Array.isArray(value) ? value : [];
    return (
      <div
        {...{ [REQUEST_FIELD_ATTRIBUTE]: field.id }}
        role="group"
        aria-labelledby={labelID}
        aria-describedby={describedBy}
        className="grid gap-2 text-sm"
      >
        <span id={labelID}>{label}</span>
        <ul
          className={cn(
            "divide-border max-h-64 divide-y overflow-y-auto rounded-md border",
            error && "border-destructive",
          )}
        >
          {options.map((option) => (
            <li key={option.value}>
              <label
                className={cn(
                  "flex min-h-11 items-center gap-3 px-3 py-2",
                  option.disabled_reason ? "text-muted-foreground" : "cursor-pointer",
                )}
              >
                <Checkbox
                  checked={chosen.includes(option.value)}
                  disabled={disabled || Boolean(option.disabled_reason)}
                  onCheckedChange={(on) =>
                    onChange(
                      field,
                      // In the form's order, whatever order they were picked in.
                      options
                        .map((one) => one.value)
                        .filter((one) =>
                          one === option.value ? on === true : chosen.includes(one),
                        ),
                    )
                  }
                />
                <OptionText option={option} />
              </label>
            </li>
          ))}
        </ul>
        {notes}
      </div>
    );
  }

  return (
    <div {...{ [REQUEST_FIELD_ATTRIBUTE]: field.id }} className="grid gap-2 text-sm">
      <label htmlFor={id}>{label}</label>
      {field.type === "select" ? (
        <Select
          value={typeof value === "string" ? value : ""}
          onValueChange={(next) => onChange(field, next)}
          disabled={disabled || nothingToChoose}
        >
          <SelectTrigger
            {...shared}
            aria-required={field.required || undefined}
            className="h-auto min-h-9 w-full text-start whitespace-normal"
          >
            <SelectValue placeholder={t("web.requests.system.choose")} />
          </SelectTrigger>
          <SelectContent position="popper" className="max-w-(--radix-select-trigger-width)">
            {options
              // Radix keeps "" for "nothing chosen" and throws on an item with it.
              .filter((option) => option.value !== "")
              .map((option) => (
                <SelectItem
                  key={option.value}
                  value={option.value}
                  disabled={Boolean(option.disabled_reason)}
                >
                  <OptionText option={option} />
                </SelectItem>
              ))}
          </SelectContent>
        </Select>
      ) : (
        <Textarea
          {...shared}
          rows={1}
          aria-required={field.required || undefined}
          value={typeof value === "string" ? value : ""}
          onChange={(event) => onChange(field, event.target.value)}
          onBlur={() => onTextDone(field)}
          className="field-sizing-content max-h-40 min-h-9 resize-none"
        />
      )}
      {notes}
    </div>
  );
}

function OptionText({ option }: { option: NonNullable<RequestSystemField["options"]>[number] }) {
  return (
    <span className="grid min-w-0 gap-0.5 wrap-anywhere">
      <span dir="auto">{option.label}</span>
      {option.disabled_reason ? (
        <span dir="auto" className="text-xs">
          {option.disabled_reason}
        </span>
      ) : null}
    </span>
  );
}
