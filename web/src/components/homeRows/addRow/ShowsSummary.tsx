import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { rowKindGroup } from "@/lib/homeRows/catalog";
import { cn } from "@/lib/utils";
import { GROUP_ICONS, GROUP_TINTS, KIND_ICONS } from "../rowIcons";
import type { RowOrigin } from "@/lib/homeRows/rowOrigin";
import { RowOriginBadge } from "../RowOriginBadge";

/** Edit row's "Shows" line: what the row is, with Change when it may change. */
export function ShowsSummary({
  sectionType,
  label,
  sentence,
  origin,
  onChange,
  kindChangeable = false,
  librariesChangeable = false,
}: {
  sectionType: string;
  label: string;
  sentence: string;
  /** Profile surface only: whether the row belongs to the server or this profile. */
  origin?: RowOrigin;
  /** Omitted when the kind cannot change (a server row on Settings > Home Screen). */
  onChange?: () => void;
  /** The form lets the profile switch the row's kind (Watching or Listening). */
  kindChangeable?: boolean;
  /** The form lets the profile choose the row's libraries. */
  librariesChangeable?: boolean;
}) {
  const t = useT();
  const group = rowKindGroup(sectionType);
  const Icon = KIND_ICONS[sectionType] ?? GROUP_ICONS[group];
  return (
    <div className="grid grid-cols-[minmax(0,1fr)] gap-2">
      <div className="flex items-center gap-2">
        <span className="text-sm font-medium">{t("web.home.addRow.shows.label")}</span>
        {origin ? <RowOriginBadge origin={origin} /> : null}
      </div>
      <div className="border-border flex items-center gap-3 rounded-xl border py-2.5 ps-2.5 pe-3">
        <span
          aria-hidden
          className={cn(
            "grid size-[34px] shrink-0 place-items-center rounded-[9px] ring-1 ring-inset",
            GROUP_TINTS[group],
          )}
        >
          <Icon className="size-[17px]" />
        </span>
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-semibold">{label}</span>
          <span className="text-muted-foreground block truncate text-[0.8125rem]">{sentence}</span>
        </span>
        {onChange ? (
          <Button
            type="button"
            size="sm"
            variant="outline"
            aria-label={t("web.home.addRow.shows.changeLabel", { kind: label })}
            onClick={onChange}
          >
            {t("web.home.addRow.shows.change")}
          </Button>
        ) : null}
      </div>
      {origin && origin !== "yours" && !onChange ? (
        <p className="text-muted-foreground text-[0.8125rem]">
          {!librariesChangeable
            ? t("web.home.addRow.shows.serverNote")
            : kindChangeable
              ? t("web.home.addRow.shows.serverNoteKindLibraries")
              : t("web.home.addRow.shows.serverNoteLibraries")}
        </p>
      ) : null}
    </div>
  );
}
