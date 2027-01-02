import {
  useRef,
  useState,
  type ComponentProps,
  type ComponentType,
  type ReactElement,
} from "react";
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

// Passes `disabled` on to the child button, which Slot's own props leave out.
const ButtonSlot = Slot.Root as ComponentType<ComponentProps<"button">>;

/**
 * Makes its child button pick the address of an invite link: at once when
 * there is one, from a menu when the public URL and the page's differ.
 *
 * The button opens the menu on click, with the library's own trigger switched
 * off. It is then the same button before and after the public URL arrives, so a
 * press or focus isn't lost, and the player's shortcuts still get their keys.
 */
export function InviteLinkMenu({
  origins,
  onPick,
  container,
  children,
}: {
  origins: string[];
  onPick: (origin: string | undefined) => void;
  /** Where the menu is mounted, by default the page body. */
  container?: HTMLElement | null;
  children: ReactElement<{ disabled?: boolean }>;
}) {
  const t = useT();
  const buttonRef = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState(false);
  const hasChoice = origins.length > 1;
  const addresses = watchTogetherInviteAddresses(origins);
  return (
    <DropdownMenu modal={false} open={open && hasChoice} onOpenChange={setOpen}>
      <DropdownMenuTrigger
        asChild
        disabled
        data-disabled={undefined}
        aria-haspopup={hasChoice ? "menu" : undefined}
        aria-expanded={hasChoice ? open : undefined}
      >
        <ButtonSlot
          ref={buttonRef}
          disabled={children.props.disabled}
          onClick={() => (hasChoice ? setOpen(!open) : onPick(origins[0]))}
        >
          {children}
        </ButtonSlot>
      </DropdownMenuTrigger>
      <DropdownMenuContent
        align="start"
        container={container}
        className="max-w-[calc(100vw-2rem)]"
        onInteractOutside={(event) => {
          // The button's own click closes the menu. Closing it on the press
          // would make that click open it again.
          if (buttonRef.current?.contains(event.target as Node)) event.preventDefault();
        }}
      >
        <DropdownMenuLabel className="text-muted-foreground text-xs font-normal">
          {t("web.watchTogether.strip.copyInvite")}
        </DropdownMenuLabel>
        {origins.map((origin, index) => (
          <DropdownMenuItem
            key={origin}
            onKeyDown={(event) => {
              // A key still held from opening the menu is not a choice.
              if (event.repeat && (event.key === "Enter" || event.key === " ")) {
                event.preventDefault();
              }
            }}
            onSelect={() => {
              // The items stay while the menu fades out. A double click must
              // not pick, and create a party, twice.
              if (!open) return;
              setOpen(false);
              onPick(origin);
            }}
          >
            <span dir="ltr" className="min-w-0 break-all">
              {addresses[index]}
            </span>
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
