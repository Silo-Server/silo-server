/** One setting on a page, for search. */
export interface SettingsSearchEntry {
  /** The message id of the label, which names the setting in every language. */
  id?: string;
  label: string;
  /** The label in English, when the interface is in another language. */
  englishLabel?: string;
}

export interface SettingsSearchItem {
  label: string;
  description?: string;
  keywords?: readonly string[];
  settings?: readonly SettingsSearchEntry[];
}

export interface SettingsSearchGroup<T extends SettingsSearchItem> {
  label: string;
  /** Extra terms that match the whole group, such as its English heading in a translated interface. */
  keywords?: readonly string[];
  /** Settings of another area: listed after an equally good match from this one. */
  secondary?: boolean;
  items: readonly T[];
}

export function countSettingsSearchItems<T extends SettingsSearchItem>(
  groups: readonly SettingsSearchGroup<T>[],
) {
  return groups.reduce((count, group) => count + group.items.length, 0);
}
