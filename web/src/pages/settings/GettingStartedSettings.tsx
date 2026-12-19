import { useState } from "react";
import type { ReactNode } from "react";
import { Link } from "react-router";
import { Heart, MonitorSmartphone, Play, Sparkles } from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { PageHeader } from "@/components/page/PageHeader";
import { IntroSheet } from "@/components/onboarding/IntroSheet";
import { Button } from "@/components/ui/button";
import { useCompactOnboardingFlow, useOnboardingState } from "@/hooks/queries/onboarding";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useT } from "@/i18n";

/**
 * Settings → Getting started: resume or replay the introduction, and the
 * other first-run steps a profile can come back to. Listed only on servers
 * with the compact introduction (compact_flow).
 */
export default function GettingStartedSettings() {
  const t = useT();
  const { profile } = useCurrentProfile();
  const actingAdmin = useIsActingAdmin();
  // The sessions page is for whoever manages the account's sign-ins.
  const canManageSignIns = actingAdmin || profile?.is_primary === true;
  const state = useOnboardingState();
  const flow = useCompactOnboardingFlow();
  const sheet = flow.data?.steps.find((step) => step.kind === "sheet");
  const favorites = sheet?.actions?.find((action) => action.id === "favorites");
  const [open, setOpen] = useState(false);
  const done = state.data?.done === true;

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("web.settings.gettingStarted.title")}
        subtitle={t("web.settings.gettingStarted.subtitle")}
      />

      <Section
        icon={Sparkles}
        title={t("web.settings.gettingStarted.intro.title")}
        description={t("web.settings.gettingStarted.intro.description")}
      >
        <Button disabled={!sheet || !state.data} onClick={() => setOpen(true)}>
          {done
            ? t("web.settings.gettingStarted.intro.replay")
            : t("web.settings.gettingStarted.intro.resume")}
        </Button>
      </Section>

      <Section
        icon={Play}
        title={t("web.settings.gettingStarted.playback.title")}
        description={t("web.settings.gettingStarted.playback.description")}
      >
        <Button variant="outline" asChild>
          <Link to="/settings/playback">{t("web.settings.gettingStarted.playback.open")}</Link>
        </Button>
      </Section>

      {favorites ? (
        <Section
          icon={Heart}
          title={t("web.settings.gettingStarted.favorites.title")}
          description={t("web.settings.gettingStarted.favorites.description")}
        >
          <Button variant="outline" asChild>
            <Link to="/taste-seed?from=settings">{t("web.onboarding.sheet.pickFavorites")}</Link>
          </Button>
        </Section>
      ) : null}

      {canManageSignIns ? (
        <Section
          icon={MonitorSmartphone}
          title={t("web.settings.gettingStarted.device.title")}
          description={t("web.settings.gettingStarted.device.description")}
        >
          <Button variant="outline" asChild>
            <Link to="/settings/sessions">{t("web.settings.gettingStarted.device.open")}</Link>
          </Button>
        </Section>
      ) : null}

      {open && sheet && flow.data ? (
        <IntroSheet
          tourId={flow.data.tour_id}
          sheet={sheet}
          mode={done ? "replay" : "resume"}
          onClose={() => setOpen(false)}
        />
      ) : null}
    </div>
  );
}

function Section({
  icon: Icon,
  title,
  description,
  children,
}: {
  icon: LucideIcon;
  title: string;
  description: string;
  children: ReactNode;
}) {
  return (
    <section className="surface-panel rounded-2xl border-0 p-6">
      <div className="flex items-start gap-4">
        <div className="bg-primary/10 text-primary flex h-12 w-12 shrink-0 items-center justify-center rounded-full">
          <Icon className="h-6 w-6" aria-hidden="true" />
        </div>
        <div className="min-w-0 flex-1 space-y-3">
          <div>
            <h2 className="text-base font-semibold">{title}</h2>
            <p className="text-muted-foreground mt-1 text-sm">{description}</p>
          </div>
          {children}
        </div>
      </div>
    </section>
  );
}
