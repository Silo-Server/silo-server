import { Link } from "react-router";

import type { AdminTvSettings } from "@/api/v2/adminTv";
import { useT } from "@/i18n";
import { adminSettingsHref } from "@/lib/adminSettingsSearch";

/** Says that nobody is shown the Channels list's channels, or its live ones, while a switch keeps them out. */
export function ChannelsOffNotices({
  settings,
  live,
}: {
  settings: AdminTvSettings | undefined;
  /** The page shown has live channels. */
  live: boolean;
}) {
  const t = useT();
  const label = t("web.tv.title");
  return (
    <>
      {settings && !settings.enabled ? (
        <p role="status" className="surface-panel-subtle rounded-xl p-3 text-sm">
          {t("web.admin.tv.channels.offNotice", {
            label,
            link: (chunks) => (
              <Link className="underline" to={adminSettingsHref("live-tv")}>
                {chunks}
              </Link>
            ),
          })}
        </p>
      ) : null}
      {settings?.enabled && !settings.live_enabled && live && (
        <p role="status" className="surface-panel-subtle rounded-xl p-3 text-sm">
          {t("web.admin.tv.live.off.live", {
            link: (chunks) => (
              <Link className="underline" to={adminSettingsHref("live-tv")}>
                {chunks}
              </Link>
            ),
          })}
        </p>
      )}
    </>
  );
}
