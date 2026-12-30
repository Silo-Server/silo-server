import type { MessageKey } from "@/i18n";

export const REASON_FIELDS = [
  { key: "notify_next_up", labelKey: "web.settings.notifications.reason.nextUp" },
] as const satisfies readonly { key: string; labelKey: MessageKey }[];

// Destinations (webhooks and plugin destinations) also carry the request
// toggle, which also covers watchlist.available; it is not an episode reason,
// so the profile preferences section keeps REASON_FIELDS. Issue updates ride
// this toggle too (internal/notifications/issue_notifier.go).
export const DESTINATION_NOTIFY_FIELDS: readonly {
  key: DestinationNotifyKey;
  labelKey: MessageKey;
  helpKey?: MessageKey;
}[] = [
  ...REASON_FIELDS,
  {
    key: "notify_requests",
    labelKey: "web.settings.notifications.reason.requests",
    helpKey: "web.settings.notifications.reason.requestsHelp",
  },
];

export type DestinationNotifyKey = (typeof REASON_FIELDS)[number]["key"] | "notify_requests";
