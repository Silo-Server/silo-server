import type { ReactElement } from "react";
import { Slot } from "radix-ui";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useWatchTogetherInviteLinks } from "@/hooks/useWatchTogetherInviteLinks";
import { useT } from "@/i18n";
import { watchTogetherInviteAddresses, type WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { copyWatchTogetherInvite } from "@/lib/watchTogetherActions";

/**
 * Makes its child button copy the room's invite link. When the public URL and
 * the page's address differ, the button opens a menu to pick one.
 */
export function InviteLinkMenu({
  room,
  children,
}: {
  room: WatchTogetherRoomSnapshot;
  children: ReactElement<{ disabled?: boolean }>;
}) {
  const t = useT();
  const { links, isLoading } = useWatchTogetherInviteLinks(room.invite_path);
  const copy = (link: string | undefined) => void copyWatchTogetherInvite(link, room.code);

  if (links.length < 2) {
    return (
      <Slot.Root {...{ disabled: isLoading }} onClick={() => copy(links[0])}>
        {children}
      </Slot.Root>
    );
  }
  const addresses = watchTogetherInviteAddresses(links);
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>{children}</DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="max-w-[calc(100vw-2rem)]">
        <DropdownMenuLabel className="text-muted-foreground text-xs font-normal">
          {t("web.watchTogether.strip.copyInvite")}
        </DropdownMenuLabel>
        {links.map((link, index) => (
          <DropdownMenuItem key={link} onSelect={() => copy(link)}>
            <span dir="ltr" className="min-w-0 break-all">
              {addresses[index]}
            </span>
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
