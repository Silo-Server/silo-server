import type { RequestSystemField, RequestSystemForm } from "@/api/requestSystem";

// The rules of a form a request plugin sends, apart from how it is drawn.

export type RequestFieldValue = string | string[] | boolean;
export type RequestFormValues = Record<string, RequestFieldValue>;

const INPUT_TYPES = ["select", "multiselect", "toggle", "text"] as const;
type InputType = (typeof INPUT_TYPES)[number];

/** A field these screens can take a value for. */
export type RequestInputField = RequestSystemField & { type: InputType };

export function isInputField(field: RequestSystemField): field is RequestInputField {
  return (INPUT_TYPES as readonly string[]).includes(field.type);
}

/** Has a type newer than these screens. */
function isUnknownField(field: RequestSystemField): boolean {
  return !isInputField(field) && field.type !== "info";
}

/** The fields to draw: an optional one of an unknown type is left out. */
export function visibleFields(form: RequestSystemForm): RequestSystemField[] {
  return form.fields.filter((field) => !isUnknownField(field));
}

/** A required field these screens can't draw: the request can't be finished here. */
export function hasUnknownRequiredField(form: RequestSystemForm): boolean {
  return form.fields.some((field) => field.required && isUnknownField(field));
}

/** Whether the form has anything to read or fill in, or something only another client can. */
export function needsPerson(form: RequestSystemForm): boolean {
  return visibleFields(form).length > 0 || hasUnknownRequiredField(form);
}

function selectable(field: RequestInputField, value: string, saved: unknown): boolean {
  const isSaved = Array.isArray(saved) ? saved.includes(value) : saved === value;
  return (field.options ?? []).some(
    (option) =>
      option.value === value && (!option.disabled_reason || isSaved) && option.value !== "",
  );
}

/** The value when the field still takes it, else undefined. */
function accepted(
  field: RequestInputField,
  value: unknown,
  saved?: unknown,
): RequestFieldValue | undefined {
  switch (field.type) {
    case "select":
      return typeof value === "string" && selectable(field, value, saved) ? value : undefined;
    case "multiselect":
      return Array.isArray(value)
        ? value.filter(
            (one): one is string => typeof one === "string" && selectable(field, one, saved),
          )
        : undefined;
    case "toggle":
      return typeof value === "boolean" ? value : undefined;
    case "text":
      return typeof value === "string" ? value : undefined;
  }
}

/**
 * The values a form starts from: what the person already set, where the form
 * still offers it, then the plugin's defaults. A choice in `saved` stays while
 * it is listed, also when nobody could choose it now.
 */
export function initialValues(
  form: RequestSystemForm,
  previous: RequestFormValues = {},
  saved: RequestFormValues = {},
): RequestFormValues {
  const values: RequestFormValues = {};
  for (const field of form.fields) {
    if (!isInputField(field)) continue;
    const value =
      accepted(field, previous[field.id], saved[field.id]) ?? accepted(field, field.default);
    if (value !== undefined) values[field.id] = value;
    // A switch always shows on or off, so it always has a value to send.
    else if (field.type === "toggle") values[field.id] = false;
  }
  return values;
}

function isEmpty(value: RequestFieldValue | undefined): boolean {
  if (value === undefined) return true;
  return typeof value === "string" ? value.trim() === "" : Array.isArray(value) && !value.length;
}

/**
 * The values to send: only fields on the form, and none left empty. A list is
 * always sent, so the plugin can tell one the person emptied from one it was
 * not told about.
 */
export function submittedValues(
  form: RequestSystemForm,
  values: RequestFormValues,
): RequestFormValues {
  return Object.fromEntries(
    form.fields.flatMap((field) => {
      const value = isInputField(field) ? values[field.id] : undefined;
      if (field.type === "multiselect") return [[field.id, value ?? []]];
      return value === undefined || isEmpty(value) ? [] : [[field.id, value]];
    }),
  );
}

/** The required fields without a value. A switch has one either way. */
export function missingFields(
  form: RequestSystemForm,
  values: RequestFormValues,
): RequestInputField[] {
  return form.fields
    .filter(isInputField)
    .filter((field) => field.required && isEmpty(values[field.id]));
}

/** Whether two readings of a form ask the same, whatever they suggest as answers. */
export function sameQuestions(before: RequestSystemForm, after: RequestSystemForm): boolean {
  const questions = (form: RequestSystemForm) =>
    JSON.stringify(form.fields.map(({ default: _suggested, ...question }) => question));
  return questions(before) === questions(after);
}
