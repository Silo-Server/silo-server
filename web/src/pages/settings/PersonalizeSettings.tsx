import { useState } from "react";
import { Link } from "react-router";
import { Sparkles, ArrowRight, Heart, Map } from "lucide-react";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { useFavorites } from "@/hooks/queries/favorites";
import {
  useOnboardingCapabilities,
  useOnboardingFlow,
  useOnboardingState,
} from "@/hooks/queries/onboarding";
import { usePrefetchTasteSeedItems } from "@/hooks/queries/tasteSeed";
import { IntroSheet } from "@/components/onboarding/IntroSheet";
import { useCompactIntroduction } from "@/components/onboarding/useCompactIntroduction";
import { TourHost } from "@/components/onboarding/TourHost";
import { NotInterestedList } from "@/components/settings/NotInterestedList";
import { useT } from "@/i18n";

/**
 * Re-entry point for the taste-seeding flow. Always links to /taste-seed —
 * the page itself handles already-favorited items by pre-marking them, so
 * users can both add new picks and review their existing ones from here.
 */
export default function PersonalizeSettings() {
  const t = useT();
  const { data: favorites } = useFavorites();
  usePrefetchTasteSeedItems();
  const favoriteCount = favorites?.length ?? 0;
  const [replaying, setReplaying] = useState(false);
  // A server with the compact introduction replays that sheet; an older one
  // the multi-step tour. Fetch lazily: a flow loads only when asked for.
  // Until the capabilities answer, the button waits: a click must not pick
  // the tour on a server that has the sheet. A failed read means an older
  // server, which keeps the tour.
  const capabilities = useOnboardingCapabilities();
  const capabilitiesKnown = capabilities.data !== undefined || capabilities.isError;
  const compact = capabilities.data?.compact_flow === true;
  const flow = useOnboardingFlow({ enabled: replaying && !compact });
  const intro = useCompactIntroduction();
  // Read on compact servers: the button says Resume for an unfinished one.
  const state = useOnboardingState({ enabled: compact });
  const compactFailed = replaying && compact && (intro.failed || state.isError);
  const startReplay = () => {
    setReplaying(true);
    if (compact) intro.open();
  };
  const stopReplay = () => {
    setReplaying(false);
    intro.close();
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("web.settings.personalize.title")}
        subtitle={t("web.settings.personalize.subtitle")}
      />

      <div className="surface-panel rounded-2xl border-0 p-6">
        <div className="flex items-start gap-4">
          <div className="bg-primary/10 text-primary flex h-12 w-12 shrink-0 items-center justify-center rounded-full">
            <Sparkles className="h-6 w-6" />
          </div>
          <div className="min-w-0 flex-1 space-y-3">
            <div>
              <h3 className="text-base font-semibold">
                {t("web.settings.personalize.refineTitle")}
              </h3>
              <p className="text-muted-foreground mt-1 text-sm">
                {t("web.settings.personalize.refineDescription")}
              </p>
            </div>
            <Button asChild>
              <Link to="/taste-seed?from=settings">
                {t("web.settings.personalize.openPicker")}
                <ArrowRight className="ms-1 h-4 w-4" />
              </Link>
            </Button>
          </div>
        </div>
      </div>

      <NotInterestedList />

      <div className="surface-panel rounded-2xl border-0 p-6">
        <div className="flex items-start gap-4">
          <div className="bg-primary/10 text-primary flex h-12 w-12 shrink-0 items-center justify-center rounded-full">
            <Map className="h-6 w-6" />
          </div>
          <div className="min-w-0 flex-1 space-y-3">
            <div>
              {/* A compact server's replay is the stepped introduction, as on
                  Getting started; an older server's is the feature tour. */}
              <h3 className="text-base font-semibold">
                {compact
                  ? t("web.settings.gettingStarted.intro.title")
                  : t("web.settings.personalize.tourTitle")}
              </h3>
              <p className="text-muted-foreground mt-1 text-sm">
                {compact
                  ? t("web.settings.gettingStarted.intro.description")
                  : t("web.settings.personalize.tourDescription")}
              </p>
            </div>
            {compactFailed ? (
              <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
                {t("web.onboarding.sheet.loadFailed")}
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    intro.retry();
                    if (state.isError) void state.refetch();
                  }}
                >
                  {t("common.tryAgain")}
                </Button>
              </div>
            ) : (
              <Button
                variant="outline"
                disabled={!capabilitiesKnown || (replaying && compact)}
                aria-busy={replaying && compact && intro.loading}
                onClick={startReplay}
              >
                {!compact
                  ? t("web.settings.personalize.startTour")
                  : state.data && !state.data.done
                    ? t("web.settings.gettingStarted.intro.resume")
                    : t("web.settings.gettingStarted.intro.replay")}
              </Button>
            )}
          </div>
        </div>
      </div>

      {replaying && !compact && flow.data && flow.data.steps.length > 0 && (
        <TourHost flow={flow.data} onDone={stopReplay} />
      )}
      {replaying && compact && intro.sheet && intro.tourId && state.data && (
        <IntroSheet
          tourId={intro.tourId}
          sheet={intro.sheet}
          mode={state.data.done ? "replay" : "resume"}
          tasks={capabilities.data?.tasks === true}
          onClose={stopReplay}
        />
      )}

      <div className="text-muted-foreground flex items-center gap-2 px-2 text-sm">
        <Heart className="h-4 w-4" />
        <span>
          {favoriteCount === 0
            ? t("web.settings.personalize.noFavorites")
            : t("web.settings.personalize.favoriteCount", {
                count: favoriteCount,
                count_text: favoriteCount,
              })}
        </span>
      </div>
    </div>
  );
}
