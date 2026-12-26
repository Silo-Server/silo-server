import { Shapes } from "lucide-react";

import type { TVProgramKind } from "@/api/v2/tv";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useT } from "@/i18n";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";

const ALL = "all";

/**
 * Keeps the guide and On Now to the channels with one kind of program on now.
 * The kinds are the ones the guide colors by, each beside its color.
 */
export function ProgramTypeFilter({
  value,
  onChange,
  className,
}: {
  value: TVProgramKind | undefined;
  onChange: (kind: TVProgramKind | undefined) => void;
  /** The look of the button, which is the page's chips'. */
  className: string;
}) {
  const t = useT();
  const label = t("web.tv.typeFilter.label");
  const name = value && t(`web.tv.kind.${value}`);
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          className={className}
          title={label}
          aria-label={name ? t("web.tv.typeFilter.named", { type: name }) : label}
        >
          <Shapes aria-hidden="true" className="size-4 shrink-0" />
          <span className={name ? undefined : "@max-[40rem]/tv:sr-only"}>{name ?? label}</span>
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-48">
        <DropdownMenuRadioGroup
          value={value ?? ALL}
          onValueChange={(next) => onChange(PROGRAM_KINDS.find((kind) => kind === next))}
        >
          <DropdownMenuRadioItem value={ALL}>{t("web.tv.typeFilter.all")}</DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          {PROGRAM_KINDS.map((kind) => (
            <DropdownMenuRadioItem key={kind} value={kind} data-kind={kind}>
              <span aria-hidden="true" className="tv-kind-swatch" />
              {t(`web.tv.kind.${kind}`)}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
