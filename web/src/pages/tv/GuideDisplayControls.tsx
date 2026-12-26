import { Palette, Rows4 } from "lucide-react";

import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useT } from "@/i18n";
import { GUIDE_COLOR_BY, type GuideColorBy } from "@/lib/tv/guideColor";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";

/**
 * How the Full Guide is drawn: short rows or roomy ones, and what its
 * program cells are tinted by. Tinted by type, the menu names each kind
 * beside its color, so the colors are never the only thing that says it.
 */
export function GuideDisplayControls({
  compact,
  onCompact,
  colorBy,
  onColorBy,
}: {
  compact: boolean;
  onCompact: (compact: boolean) => void;
  colorBy: GuideColorBy;
  onColorBy: (colorBy: GuideColorBy) => void;
}) {
  const t = useT();
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="rounded-full"
            title={t("web.tv.guide.colorBy.label")}
          >
            <Palette aria-hidden="true" />
            <span className="@max-[58rem]/tv:sr-only">{t("web.tv.guide.colorBy.label")}</span>
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="min-w-48">
          <DropdownMenuLabel>{t("web.tv.guide.colorBy.label")}</DropdownMenuLabel>
          <DropdownMenuRadioGroup
            value={colorBy}
            onValueChange={(value) => {
              const next = GUIDE_COLOR_BY.find((option) => option === value);
              if (next) onColorBy(next);
            }}
          >
            {GUIDE_COLOR_BY.map((option) => (
              <DropdownMenuRadioItem key={option} value={option}>
                {t(`web.tv.guide.colorBy.${option}`)}
              </DropdownMenuRadioItem>
            ))}
          </DropdownMenuRadioGroup>
          {colorBy === "type" ? (
            <>
              <DropdownMenuSeparator />
              <ul
                aria-label={t("web.tv.guide.colorBy.legend")}
                className="list-none space-y-1 px-2 py-1.5 text-xs"
              >
                {PROGRAM_KINDS.map((kind) => (
                  <li key={kind} data-kind={kind} className="flex items-center gap-2">
                    <span aria-hidden="true" className="tv-kind-swatch" />
                    {t(`web.tv.kind.${kind}`)}
                  </li>
                ))}
              </ul>
            </>
          ) : null}
        </DropdownMenuContent>
      </DropdownMenu>
      <Button
        type="button"
        variant={compact ? "default" : "ghost"}
        size="sm"
        className="rounded-full"
        aria-pressed={compact}
        title={t("web.tv.guide.compactRows")}
        onClick={() => onCompact(!compact)}
      >
        <Rows4 aria-hidden="true" />
        <span className="@max-[58rem]/tv:sr-only">{t("web.tv.guide.compactRows")}</span>
      </Button>
    </>
  );
}
