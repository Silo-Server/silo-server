import { Check } from "lucide-react";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { MemberAvatar } from "../MemberAvatar";
import { memberKey, memberTints, guestReadyCount } from "../members";

export function ReadyCheckRow({ room }: { room: WatchTogetherRoomSnapshot }) {
  const t = useT();
  const members = room.members?.filter((member) => !member.is_host) ?? [];
  const tints = memberTints(room.members);
  const { ready, total } = guestReadyCount(room);
  if (total === 0) return null;
  return (
    <div className="surface-panel-subtle flex flex-wrap items-center gap-4 rounded-xl px-4 py-3">
      <div>
        <div className="text-sm font-semibold">{t("web.watchTogether.readyCheck.title")}</div>
        <div className="text-muted-foreground text-xs">
          {t("web.watchTogether.presence.ready", {
            ready: ready,
            total,
            total_text: total,
          })}
        </div>
      </div>
      <ul className="flex min-w-0 flex-wrap items-center gap-3">
        {members.map((member) => (
          <li key={memberKey(member)} className="flex max-w-full items-center gap-1.5 text-sm">
            <MemberAvatar
              name={member.display_name}
              tint={tints.get(memberKey(member))}
              size="sm"
            />
            <span
              dir="auto"
              className={cn("min-w-0 truncate", !member.lobby_ready && "text-muted-foreground")}
            >
              {member.display_name}
            </span>
            {member.lobby_ready ? (
              <Check
                className="size-3.5 shrink-0 text-emerald-400"
                aria-label={t("web.watchTogether.readyCheck.ready")}
              />
            ) : (
              <span
                aria-label={t("watchParty.seat.notReady")}
                className="inline-block size-3 shrink-0 rounded-full border border-white/25"
              />
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}
