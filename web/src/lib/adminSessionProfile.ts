import type { MessageKey, TextValues } from "@/i18n";

/**
 * Who watched, for a live session or a history row: the profile's name, or for
 * someone without an account "Alex · guest of sam", as their profile ID names
 * no profile.
 */
export function sessionProfileLabel(
  t: (id: MessageKey, values?: TextValues) => string,
  session: {
    watch_party_guest?: boolean;
    profile_name?: string;
    profile_id?: string;
    username?: string;
    user_id: number;
  },
): string {
  const name = session.profile_name?.trim();
  if (session.watch_party_guest) {
    return t("web.admin.common.partyGuestOf", {
      name: name || t("web.watchTogether.guests.badge"),
      host: session.username || t("web.admin.activity.userFallback", { id: session.user_id }),
    });
  }
  return name || session.profile_id?.trim() || "";
}
