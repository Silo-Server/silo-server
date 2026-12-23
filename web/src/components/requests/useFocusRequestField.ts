import { useEffect, useRef, type RefObject } from "react";

/** Marks the box around a field of a request system's form with the field's ID. */
export const REQUEST_FIELD_ATTRIBUTE = "data-request-field";

/**
 * Returns a function that moves the focus to a field whose error is being
 * shown, so a screen reader reads the field with it. A field that is locked
 * while its form is sent takes no focus, so the move waits until it is not.
 */
export function useFocusRequestField(container: RefObject<HTMLElement | null>, locked: boolean) {
  const next = useRef<string | null>(null);
  useEffect(() => {
    if (next.current === null || locked) return;
    const box = [
      ...(container.current?.querySelectorAll(`[${REQUEST_FIELD_ATTRIBUTE}]`) ?? []),
    ].find((one) => one.getAttribute(REQUEST_FIELD_ATTRIBUTE) === next.current);
    next.current = null;
    box?.querySelector<HTMLElement>("button:not(:disabled), textarea")?.focus();
  });
  return (id: string) => {
    next.current = id;
  };
}
