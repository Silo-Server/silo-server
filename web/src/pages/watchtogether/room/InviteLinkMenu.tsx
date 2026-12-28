import type { ReactElement } from "react";
import { Slot } from "radix-ui";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useT } from "@/i18n";
import { watchTogetherInviteAddresses } from "@/lib/watchTogether";

/**
 * Makes its child button pick the address of an invite link: at once when
 * there is one, from a menu when the public URL and the page's differ.
 */
export function InviteLinkMenu({
  origins,
  onPick,
  children,
}: {
  origins: string[];
  onPick: (origin: string | undefined) => void;
  children: ReactElement;
}) {
  const t = useT();
  if (origins.length < 2) {
    return <Slot.Root onClick={() => onPick(origins[0])}>{children}</Slot.Root>;
  }
  const addresses = watchTogetherInviteAddresses(origins);
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>{children}</DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="max-w-[calc(100vw-2rem)]">
        <DropdownMenuLabel className="text-muted-foreground text-xs font-normal">
          {t("web.watchTogether.strip.copyInvite")}
        </DropdownMenuLabel>
        {origins.map((origin, index) => (
          <DropdownMenuItem key={origin} onSelect={() => onPick(origin)}>
            <span dir="ltr" className="min-w-0 break-all">
              {addresses[index]}
            </span>
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
