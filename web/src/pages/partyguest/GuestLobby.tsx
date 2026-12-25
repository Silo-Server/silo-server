import { useState } from "react";
import { decodeThumbhash } from "@/lib/thumbhash";
import type { PartyGuestTitle } from "@/api/v2/partyGuest";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { MemberAvatar } from "@/pages/watchtogether/room/MemberAvatar";
import { GuestBadge } from "@/components/watchtogether/GuestBadge";
import { memberKey, memberTints } from "@/pages/watchtogether/room/members";
import { itemHeadline } from "@/pages/watchtogether/room/stage/StagedHero";
import type { GuestRoomConnection } from "./useGuestRoomConnection";

function thumbhashImage(hash: string | undefined) {
  if (!hash) return undefined;
  try {
    return { backgroundImage: `url(${decodeThumbhash(hash)})`, backgroundSize: "cover" };
  } catch {
    // Provider artwork is stored unchecked; without the placeholder it is plain.
    return undefined;
  }
}

/** Where a guest waits: what is on, who is here, and what the party waits for. */
export function GuestLobby({
  connection,
  onRejoin,
  onLeave,
}: {
  connection: GuestRoomConnection;
  /** Set while the party plays and this guest closed the player. */
  onRejoin?: () => void;
  onLeave: () => void;
}) {
  const t = useT();
  const [askLeave, setAskLeave] = useState(false);
  const { guestRoom, room, title } = connection;
  const host = guestRoom?.host_name ?? "";
  const members = room?.members ?? [];
  const tints = memberTints(members);

  let status = t("web.partyGuest.lobby.waiting", { host });
  if (!guestRoom) status = t("web.watchTogether.room.connecting");
  else if (connection.connectionState !== "connected") {
    status = t("web.partyGuest.lobby.reconnecting");
  } else if (!guestRoom.host_connected) status = t("web.partyGuest.lobby.hostAway", { host });
  else if (guestRoom.up_next) status = t("web.partyGuest.lobby.upNext");
  else if (onRejoin) status = t("web.watchTogether.playing.eyebrow");

  return (
    <main className="mx-auto flex min-h-dvh w-full max-w-3xl flex-col gap-4 px-4 py-6 sm:py-10">
      <header className="flex items-center justify-between gap-3">
        <h1 className="text-lg font-semibold tracking-tight">
          {t("web.partyGuest.documentTitle")}
        </h1>
        <Button type="button" variant="outline" size="sm" onClick={() => setAskLeave(true)}>
          {t("web.partyGuest.leave")}
        </Button>
      </header>

      <section className="relative overflow-hidden rounded-xl border border-white/10">
        {title ? <Artwork title={title} /> : null}
        <div className="relative flex gap-5 p-5 sm:p-6">
          {title ? (
            <div
              className="media-card-image hidden aspect-[2/3] w-28 shrink-0 overflow-hidden sm:block"
              style={thumbhashImage(title.poster_thumbhash)}
            >
              {title.poster_url ? (
                <img src={title.poster_url} alt="" className="h-full w-full object-cover" />
              ) : null}
            </div>
          ) : null}
          <div className="flex min-w-0 flex-1 flex-col justify-center gap-3 wrap-anywhere">
            {title ? (
              <h2 className="text-xl font-semibold tracking-tight sm:text-2xl" dir="auto">
                {itemHeadline(title, t)}
              </h2>
            ) : null}
            <p role="status" className="text-muted-foreground text-sm" dir="auto">
              {status}
            </p>
            {onRejoin ? (
              <Button type="button" className="self-start" onClick={onRejoin}>
                {t("web.watchTogether.playing.rejoin")}
              </Button>
            ) : null}
          </div>
        </div>
      </section>

      {members.length > 0 ? (
        <section className="surface-panel-subtle rounded-xl px-4 py-3">
          <h2 className="text-muted-foreground text-xs font-semibold">
            {t("web.partyGuest.lobby.people")}
          </h2>
          <ul className="mt-2 flex flex-col gap-2">
            {members.map((member) => (
              <li key={memberKey(member)} className="flex min-w-0 items-center gap-2 text-sm">
                <MemberAvatar
                  size="sm"
                  name={member.display_name}
                  tint={tints.get(memberKey(member))}
                />
                <span className="min-w-0 truncate" dir="auto">
                  {member.display_name}
                </span>
                {member.is_host ? (
                  <span className="text-muted-foreground shrink-0 rounded-full border border-white/10 px-1.5 py-0.5 text-[0.625rem] font-semibold tracking-wide uppercase">
                    {t("watchParty.seat.host")}
                  </span>
                ) : null}
                {member.is_self ? (
                  <span className="text-muted-foreground shrink-0">
                    {t("web.watchTogether.rail.you")}
                  </span>
                ) : null}
                {member.is_guest ? <GuestBadge /> : null}
              </li>
            ))}
          </ul>
        </section>
      ) : null}

      <ConfirmDialog
        open={askLeave}
        onOpenChange={setAskLeave}
        title={t("web.partyGuest.leaveTitle")}
        description={t("web.partyGuest.ended.newLink")}
        confirmLabel={t("web.partyGuest.leave")}
        variant="destructive"
        onConfirm={() => {
          setAskLeave(false);
          onLeave();
        }}
      />
    </main>
  );
}

function Artwork({ title }: { title: PartyGuestTitle }) {
  return (
    <>
      {title.backdrop_url ? (
        <img
          src={title.backdrop_url}
          alt=""
          className="absolute inset-0 h-full w-full object-cover opacity-25"
        />
      ) : null}
      <div className="from-background via-background/90 absolute inset-0 bg-gradient-to-r to-transparent rtl:bg-gradient-to-l" />
    </>
  );
}
