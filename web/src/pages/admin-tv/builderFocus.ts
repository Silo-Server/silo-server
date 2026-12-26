import type { PresetFocus } from "./channelPresets";

/** Moves focus to a control by its id: the field itself, or the first control inside it. */
export function focusControl(id: string) {
  const element = document.getElementById(id);
  if (!element) return;
  const target = element.matches("input, button, select, textarea")
    ? element
    : // A field that holds a typed value takes focus there, not on the menu beside it.
      (element.querySelector<HTMLElement>("input[inputmode]") ??
      element.querySelector<HTMLElement>(
        'input:not([type="hidden"]):not([type="file"]), button, [role="combobox"]',
      ));
  const disclosure = target?.closest("details");
  if (disclosure) disclosure.open = true;
  reveal(target);
}

/** Focuses a control, clear of the bar at the bottom and the preview at the top. */
function reveal(control: HTMLElement | null | undefined) {
  // Shown as focused after a click too: the page moved there by itself.
  control?.focus({ preventScroll: true, focusVisible: true } as FocusOptions);
  control?.scrollIntoView?.({ block: "center" });
}

/** Where a preset starts: the one value it leaves to choose. */
export function focusStart(
  focus: PresetFocus,
  ids: { name: string; sources: string; libraries: string; rules: string },
) {
  if (focus === "rule") {
    // A rule line is its field, its operator, then its value.
    const controls = document
      .getElementById(ids.rules)
      ?.querySelectorAll<HTMLElement>('[data-rule-list] [role="combobox"], [data-rule-list] input');
    reveal(controls?.[2] ?? controls?.[0]);
    return;
  }
  focusControl(
    focus === "series" || focus === "collections"
      ? ids.sources
      : focus === "libraries"
        ? ids.libraries
        : ids.name,
  );
}
