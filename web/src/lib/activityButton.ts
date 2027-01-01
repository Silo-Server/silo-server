/**
 * Marks the root while the desktop activity button shows, so the headers it
 * would cover leave room for it (`clear-activity-button` in app.css).
 */
export function publishActivityButton(visible: boolean) {
  document.documentElement.toggleAttribute("data-activity-button", visible);
}
