import "@/styles/player-hud.css";
import type { ComponentProps } from "react";
import { X } from "lucide-react";

import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import type { PlaybackInfoSection } from "../playback-info";

/**
 * The playback information panel of the library player and the live one: its
 * place over the picture, its heading with Close, and its rows.
 *
 * A labelled region, not a dialog: it is not modal, and a dialog would switch
 * off the player's shortcuts and the skip pill's focus.
 */
export function PlaybackInfoPanel({
  sections,
  onClose,
  className,
  headerClassName,
  valueClassName = "truncate",
  ...props
}: {
  sections: readonly PlaybackInfoSection[];
  onClose: () => void;
  headerClassName?: string;
  /** How a value too long for its line is shown: cut short, unless told otherwise. */
  valueClassName?: string;
} & ComponentProps<"div">) {
  const t = useT();
  return (
    <div
      role="region"
      aria-label={t("web.player.info.heading")}
      className={cn(
        "hud-panel hud-panel-scroll absolute top-[max(5rem,calc(env(safe-area-inset-top)+4.5rem))] left-[max(1rem,env(safe-area-inset-left))] z-50 sm:left-[max(2rem,env(safe-area-inset-left))] rtl:right-[max(1rem,env(safe-area-inset-right))] rtl:left-auto sm:rtl:right-[max(2rem,env(safe-area-inset-right))]",
        className,
      )}
      {...props}
    >
      <div className={cn("hud-panel-header pe-2", headerClassName)}>
        <span>{t("web.player.info.heading")}</span>
        <button
          type="button"
          onClick={onClose}
          className="hud-icon-btn"
          aria-label={t("web.player.info.close")}
        >
          <X />
        </button>
      </div>
      <div className="px-4 pb-3">
        {sections.map((section) => (
          <section key={section.title} className="mt-3 first:mt-0">
            <h3 className="mb-1 text-[0.6875rem] font-bold tracking-[0.1em] text-[var(--hud-ash)] uppercase">
              {section.title}
            </h3>
            <dl>
              {section.rows.map((row, i) => (
                <div key={i} className="flex justify-between gap-4 py-0.5 text-[0.8125rem]">
                  <dt className="shrink-0 text-[var(--hud-ash)]">{row.label}</dt>
                  <dd className={cn("text-end tabular-nums", valueClassName)} title={row.value}>
                    {row.value}
                  </dd>
                </div>
              ))}
            </dl>
          </section>
        ))}
      </div>
    </div>
  );
}
