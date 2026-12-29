import { useCallback } from "react";

import type { SectionTitleKey } from "@/api/types";
import type { HomeRow } from "@/lib/homeRows/types";
import { serverText, useServerText } from "@/i18n";

/**
 * The title key a v2 section, layout entry or profile section setting carries.
 * An empty key counts as none. Until the generated v2 schema declares the
 * fields, this reads them off the response object.
 */
export function sectionTitleKey(section: object): SectionTitleKey {
  const { title_key, title_args } = section as SectionTitleKey;
  if (typeof title_key !== "string" || title_key === "") return {};
  return title_args ? { title_key, title_args } : { title_key };
}

/**
 * A section's title for display. The server's `title` stays untranslated
 * (edits keep using it, and pins save the layout's stored title); a translated
 * interface shows the catalog's text for its `title_key`, filled from
 * `title_args`, and falls back to `title` when the key or an argument is
 * missing. English shows `title` as sent.
 */
export function useSectionTitle(): (section: { title: string } & SectionTitleKey) => string {
  const serverText = useServerText();
  return useCallback(
    (section) => serverText(section.title_key, section.title_args, section.title),
    [serverText],
  );
}

/**
 * The catalog key of a home row's title while the row still has the server's
 * own title; undefined for a name someone typed.
 */
export function homeRowTitleKey(row: Pick<HomeRow, "title" | "titleKey">): HomeRow["titleKey"] {
  return row.titleKey?.title === row.title ? row.titleKey : undefined;
}

function homeRowTitleWith(
  sectionTitle: (section: { title: string } & SectionTitleKey) => string,
  row: Pick<HomeRow, "title" | "titleKey">,
): string {
  const keyed = homeRowTitleKey(row);
  return sectionTitle({ title: row.title, title_key: keyed?.key, title_args: keyed?.args });
}

/**
 * A home row's title for display: its keyed title while the row still has the
 * server's title, so a rename the user typed shows as typed.
 */
export function useHomeRowTitle(): (row: Pick<HomeRow, "title" | "titleKey">) => string {
  const sectionTitle = useSectionTitle();
  return useCallback((row) => homeRowTitleWith(sectionTitle, row), [sectionTitle]);
}

/** `useHomeRowTitle` for code outside components, in the current language. */
export function homeRowTitle(row: Pick<HomeRow, "title" | "titleKey">): string {
  return homeRowTitleWith(
    (section) => serverText(section.title_key, section.title_args, section.title),
    row,
  );
}
