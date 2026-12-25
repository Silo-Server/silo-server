import type { PartyGuestEndReason } from "@/api/v2/partyGuest";
import { useT, type MessageKey } from "@/i18n";
import { GuestCard } from "./GuestCard";

const TITLES: Record<PartyGuestEndReason, MessageKey> = {
  left: "web.partyGuest.ended.title",
  removed: "web.partyGuest.ended.removed",
  revoked: "web.partyGuest.ended.removed",
  admin: "web.partyGuest.ended.removed",
  room_ended: "web.partyGuest.ended.partyOver",
  expired: "web.partyGuest.ended.unavailable",
  disabled: "web.partyGuest.ended.unavailable",
  not_allowed: "web.partyGuest.ended.unavailable",
  unknown: "web.partyGuest.ended.unavailable",
};

/** What a guest sees once their place in the party is gone. */
export function GuestEnded({ reason }: { reason: PartyGuestEndReason }) {
  const t = useT();
  return (
    <GuestCard
      title={t(TITLES[reason])}
      // A party that is over or closed to guests has no new link to ask for.
      description={
        reason === "left"
          ? t("web.partyGuest.ended.comeBack")
          : TITLES[reason] === "web.partyGuest.ended.removed"
            ? t("web.partyGuest.ended.newLink")
            : undefined
      }
    />
  );
}
