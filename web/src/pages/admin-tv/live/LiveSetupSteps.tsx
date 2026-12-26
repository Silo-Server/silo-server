import type { ReactNode } from "react";
import { Check } from "lucide-react";
import { Link } from "react-router";

import type { AdminTvGuideSource, AdminTvSource } from "@/api/v2/adminTvLive";
import { useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { adminSettingsHref } from "@/lib/adminSettingsSearch";
import { cn } from "@/lib/utils";

import { sourceHref } from "./liveText";

/**
 * What is left to do before live channels play, for a server that has none
 * playing yet: each step says what its words mean. It goes once a source, one
 * of its channels and the feature are all on. A guide is worth having and
 * not needed, so a missing one alone does not keep the list up.
 */
export function LiveSetupSteps({
  sources,
  guides,
  addSource,
  addGuide,
}: {
  sources: readonly AdminTvSource[];
  guides: readonly AdminTvGuideSource[];
  /** The buttons that open the Add dialogs. */
  addSource: ReactNode;
  addGuide: ReactNode;
}) {
  const t = useT();
  const settings = useAdminTvSettings().data?.value;
  if (!settings) return null;
  const live = settings.enabled && settings.live_enabled;
  const running = sources.filter((source) => source.enabled);
  // Channels chosen of a source that is off play for no one while another is on.
  const chosen = (running.length > 0 ? running : sources).some(
    (source) => source.enabled_count > 0,
  );
  const on = live && running.length > 0;
  if (chosen && on) return null;
  const label = t("web.tv.title");
  const open = (source: AdminTvSource | undefined) =>
    source ? (
      <Link className="underline" to={sourceHref(source.id)}>
        {t("web.admin.tv.live.steps.choose.open", { name: source.name })}
      </Link>
    ) : null;
  // One that has channels to choose from, before one that is empty.
  const unchosen = sources.filter((source) => source.enabled_count === 0);
  const toChoose =
    unchosen.find((source) => source.enabled && source.channel_count > 0) ??
    unchosen[0] ??
    sources[0];
  const toEnable = sources.find((source) => !source.enabled && source.enabled_count > 0);
  const steps = [
    {
      done: sources.length > 0,
      title: t("web.admin.tv.live.steps.connect.title"),
      body: t("web.admin.tv.live.steps.connect.body"),
      action: addSource,
    },
    {
      done: chosen,
      title: t("web.admin.tv.live.steps.choose.title"),
      body: t("web.admin.tv.live.steps.choose.body"),
      action: open(toChoose),
    },
    {
      done: guides.length > 0,
      title: t("web.admin.tv.live.steps.guide.title"),
      body: t("web.admin.tv.live.steps.guide.body"),
      action: sources.length > 0 ? addGuide : null,
    },
    {
      done: on,
      title: t("web.admin.tv.live.steps.on.title"),
      body: t("web.admin.tv.live.steps.on.body", { label }),
      action: live ? (
        open(toEnable ?? toChoose)
      ) : (
        <Link className="underline" to={adminSettingsHref("live-tv")}>
          {t("web.admin.tv.live.steps.on.settings")}
        </Link>
      ),
    },
  ];
  const left = steps.filter((step) => !step.done);
  return (
    <section
      aria-labelledby="live-setup-steps"
      className="surface-panel space-y-4 rounded-2xl p-4 sm:p-5"
    >
      <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
        <h2 id="live-setup-steps" className="text-base font-semibold">
          {t("web.admin.tv.live.steps.title")}
        </h2>
        {/* What is done takes a line; what is left says how. */}
        <ul className="flex flex-wrap gap-x-4 gap-y-1 text-sm">
          {steps
            .filter((step) => step.done)
            .map((step) => (
              <li key={step.title} className="text-muted-foreground flex items-center gap-1.5">
                <Check className="text-success size-4" aria-hidden="true" />
                {step.title}
                <span className="sr-only"> {t("web.admin.tv.live.steps.done")}</span>
              </li>
            ))}
        </ul>
      </div>
      <ol className={cn("grid gap-4", left.length > 1 && "lg:grid-cols-2")}>
        {left.map((step) => (
          <li key={step.title} className="flex gap-3">
            <span
              aria-hidden="true"
              className="bg-muted text-foreground grid size-7 shrink-0 place-items-center rounded-full text-sm font-semibold tabular-nums"
            >
              {steps.indexOf(step) + 1}
            </span>
            <div className="min-w-0 space-y-1.5 text-sm">
              <h3 className="font-medium">{step.title}</h3>
              <p className="text-muted-foreground">{step.body}</p>
              {step.action}
            </div>
          </li>
        ))}
      </ol>
    </section>
  );
}
