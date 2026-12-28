import { Link } from "react-router";

import { useT } from "@/i18n";
import { TOUCH_HIT_AREA } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { ACCESS_SETTINGS_PATH } from "./accessText";

/** The notice an access section shows while Live TV is open to everyone. */
export function EveryoneNotice({
  messageKey,
}: {
  /** profile: a profile's own collection allowances count in either mode. */
  messageKey: "card" | "profile" | "reach";
}) {
  const t = useT();
  const label = t("web.tv.title");
  const settings = (chunks: React.ReactNode) => (
    <Link className={cn("text-foreground underline", TOUCH_HIT_AREA)} to={ACCESS_SETTINGS_PATH}>
      {chunks}
    </Link>
  );
  return (
    <p className="text-muted-foreground bg-muted/40 rounded-lg px-3 py-2 text-sm">
      {t(`web.admin.tv.access.everyone.${messageKey}`, { label, settings })}
    </p>
  );
}
