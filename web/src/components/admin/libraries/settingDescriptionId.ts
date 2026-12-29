/** The id of a setting's description, for its switch's aria-describedby. */
export function settingDescriptionId(controlId: string): string {
  return `${controlId}-description`;
}
