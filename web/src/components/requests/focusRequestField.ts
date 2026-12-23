/** Marks the box around a field of a request system's form with the field's ID. */
export const REQUEST_FIELD_ATTRIBUTE = "data-request-field";

/**
 * Moves the focus to a field with an error, after the error is drawn, so a
 * screen reader reads the field with it.
 */
export function focusRequestField(container: HTMLElement | null, id: string) {
  requestAnimationFrame(() => {
    const box = [...(container?.querySelectorAll(`[${REQUEST_FIELD_ATTRIBUTE}]`) ?? [])].find(
      (one) => one.getAttribute(REQUEST_FIELD_ATTRIBUTE) === id,
    );
    box?.querySelector<HTMLElement>("button:not(:disabled), textarea")?.focus();
  });
}
