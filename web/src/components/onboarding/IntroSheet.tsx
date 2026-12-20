import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import { Heart, X } from "lucide-react";
import { Dialog as DialogPrimitive } from "radix-ui";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { Button } from "@/components/ui/button";
import { useBranding } from "@/hooks/useBranding";
import { useAuth } from "@/hooks/useAuth";
import { useOnboardingProgress, useWriteOnboardingTask } from "@/hooks/queries/onboarding";
import { settingValueFromString } from "@/hooks/queries/admin/users";
import { useSetSettingValue } from "@/hooks/queries/settingValues";
import { useT } from "@/i18n";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { IntroPlaybackStep } from "./IntroPlaybackStep";
import { WATCH_HISTORY_STEP_TITLE, WatchHistoryStep } from "./IntroWatchHistoryStep";
import { introSteps } from "./introSteps";

/** The step ID the web records as last_step when the sheet is shown. */
export const INTRODUCTION_STEP = "introduction";

const QUALITY_KEY = SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY;
const SUBTITLE_KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;

/** The legacy spelling of 2160p, which the canonical setting refuses. */
function canonicalQuality(value: string): string {
  return value === "4k" ? "2160p" : value;
}

type SheetMode =
  /** Shown on Home to a profile that has never seen it. */
  | "first"
  /** Opened again before the profile finished or skipped it. */
  | "resume"
  /** Opened from Settings after it was finished or skipped. */
  | "replay";

interface IntroSheetProps {
  tourId: string;
  sheet: OnboardingStep;
  mode: SheetMode;
  /** Whether the server keeps onboarding tasks (capability `tasks`). */
  tasks: boolean;
  onClose: () => void;
  /** Runs after Skip, so a caller can retire what offered the sheet. */
  onSkip?: () => void;
  /**
   * Hides the sheet without unmounting it, while a video or audiobook plays:
   * the dialog closes, and the step and choices so far wait here until it
   * shows again.
   */
  suspended?: boolean;
  /**
   * The task IDs already answered or dismissed. Resuming an interrupted
   * introduction starts at the first step not among them; when none is
   * left, the sheet only finishes the introduction and closes.
   */
  closedSteps?: readonly string[];
}

/** Runs cb after two animation frames, so the frame that shows a step is past. */
function afterTwoFrames(cb: () => void) {
  const frame =
    typeof requestAnimationFrame === "function"
      ? requestAnimationFrame
      : (next: () => void) => setTimeout(next, 16);
  frame(() => frame(cb));
}

/**
 * The introduction on phone-sized and larger web screens: up to three steps,
 * playback settings, then bringing watch history, then picking favorites,
 * each left out when the server doesn't offer it. Every step has Not now
 * (record the step dismissed, go on) and Start watching (finish the
 * introduction now). Closing it is Skip, which saves nothing. A replay writes
 * no progress, since the introduction is already done. A progress write that
 * fails (a stale validator, say) stops the sheet; only a reload continues.
 */
export function IntroSheet({
  tourId,
  sheet,
  mode,
  tasks,
  onClose,
  onSkip,
  suspended = false,
  closedSteps,
}: IntroSheetProps) {
  const t = useT();
  const navigate = useNavigate();
  const { profile } = useAuth();
  const { serverName } = useBranding();
  const progress = useOnboardingProgress();
  const writeTask = useWriteOnboardingTask();
  const setSettingValue = useSetSettingValue();
  const primaryRef = useRef<HTMLButtonElement>(null);

  const steps = useRef(introSteps(sheet)).current;
  // Where this opening starts: the first open step when resuming.
  const startIndex = useRef(
    mode === "resume" && closedSteps ? steps.findIndex((id) => !closedSteps.includes(id)) : 0,
  ).current;
  const nothingLeft = startIndex === -1;
  const [stepIndex, setStepIndex] = useState(Math.max(startIndex, 0));
  const step = steps[stepIndex] ?? "playback_preferences";
  const isLast = stepIndex >= steps.length - 1;

  const settings = sheet.settings ?? [];
  const qualitySpec = settings.find((spec) => spec.key === QUALITY_KEY);
  const subtitleSpec = settings.find((spec) => spec.key === SUBTITLE_KEY);
  const initial = useRef({
    quality: qualitySpec?.value ?? "",
    subtitles: subtitleSpec?.value ?? "",
  });
  const [quality, setQuality] = useState(initial.current.quality);
  const [subtitles, setSubtitles] = useState(initial.current.subtitles);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  const requireAck = sheet.require_ack === true;
  const action = (id: string) => sheet.actions?.find((a) => a.id === id);

  // Record that the sheet was shown, so leaving without an answer reads as
  // interrupted (and earns the Home card) rather than as never seen. A
  // failure here means the progress writer stopped: say so now, before the
  // person makes choices that could not be finished.
  const seen = useRef<Promise<boolean> | null>(null);
  // Only once it is actually visible: a sheet mounted suspended (playback
  // began first) hasn't been seen, and must not count as interrupted.
  useEffect(() => {
    if (mode !== "first" || suspended || seen.current) return;
    seen.current = progress.mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP }).then(
      () => true,
      () => {
        setFailed(true);
        return false;
      },
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once per sheet, when first visible
  }, [suspended]);

  // A step just shown ignores clicks until two frames have passed, so the
  // second click of a quick double click (or a key held down) can't land on
  // the next step's button. inFlight does the same while a write runs.
  const settling = useRef(false);
  const inFlight = useRef(false);
  // Each new step takes focus on its main action.
  useEffect(() => {
    if (stepIndex === Math.max(startIndex, 0)) return;
    primaryRef.current?.focus();
    afterTwoFrames(() => {
      settling.current = false;
    });
  }, [stepIndex, startIndex]);

  // The profile the sheet was opened for. Every write below goes to it, and
  // the sequence stops if the session has moved to another profile.
  const authority = useRef(captureProfileRequestContext());

  /**
   * The settings writes the playback step needs. A value the server couldn't
   * read (resolved: false) was shown as the default; the stored value may
   * differ, so the accepted choice is written even when it looks unchanged.
   */
  function pendingWrites(): [SettingKey, string][] {
    const writes: [SettingKey, string][] = [];
    if (qualitySpec && (quality !== initial.current.quality || qualitySpec.resolved === false)) {
      writes.push([QUALITY_KEY, canonicalQuality(quality)]);
    }
    if (
      subtitleSpec &&
      (subtitles !== initial.current.subtitles || subtitleSpec.resolved === false)
    ) {
      writes.push([SUBTITLE_KEY, subtitles]);
    }
    return writes;
  }

  async function saveChoices(writes: [SettingKey, string][]) {
    const profileContext = authority.current;
    if (!profileContext) throw new StaleApiRequestContextError();
    // Only the resolution changes; the bitrate settings keep their values.
    // Each write refreshes the effective values playback reads.
    for (const [key, value] of writes) {
      if (!isCapturedProfileAuthorityActive(profileContext)) {
        throw new StaleApiRequestContextError();
      }
      await setSettingValue.mutateAsync({
        key,
        value: settingValueFromString(key, value),
        identity: { scope: "profile" },
        profileContext,
      });
    }
  }

  function requireAuthority() {
    const profileContext = authority.current;
    if (!profileContext || !isCapturedProfileAuthorityActive(profileContext)) {
      throw new StaleApiRequestContextError();
    }
  }

  /** Runs one write sequence; a failure shows the error and stops the sheet. */
  async function run(sequence: () => Promise<void>) {
    if (failed || inFlight.current) return;
    inFlight.current = true;
    setBusy(true);
    try {
      if (seen.current && !(await seen.current)) return;
      requireAuthority();
      await sequence();
    } catch {
      setFailed(true);
    } finally {
      inFlight.current = false;
      setBusy(false);
    }
  }

  function completeIntroduction() {
    if (mode === "replay") return Promise.resolve();
    return progress.mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP, completed: true });
  }

  // The playback step's choices. With choices to save, in an order a failure
  // at any step can recover from:
  //  1. playback_preferences deferred: never weaker than a stored answer, so
  //     it only marks the choices as owed;
  //  2. progress, before any choice is saved, so a refused write (a stale
  //     validator: the introduction finished on another device) saves
  //     nothing. Start watching writes it completed; Next writes only
  //     last_step, the same revision check without finishing;
  //  3. the choices, to the profile the sheet was opened for;
  //  4. playback_preferences answered.
  // If 3 or 4 fails, the task stays deferred and Home offers "Finish setting
  // up" next time; the sheet shows the error now. With nothing to save (both
  // choices are the values read), there is nothing to owe: the answer is
  // best effort.
  async function savePlayback(complete: boolean) {
    const writes = pendingWrites();
    if (writes.length > 0 && tasks) {
      await writeTask.mutateAsync({ id: "playback_preferences", state: "deferred" });
    }
    if (complete) await completeIntroduction();
    else if (mode !== "replay") {
      await progress.mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP });
    }
    await saveChoices(writes);
    requireAuthority();
    if (tasks) {
      const answered = writeTask.mutateAsync({ id: "playback_preferences", state: "answered" });
      if (writes.length > 0) await answered;
      else void answered.catch(() => undefined);
    }
  }

  /** Ends the introduction (progress completed) and leaves, to route if given. */
  async function end(route?: string) {
    await completeIntroduction();
    // Nothing more for a profile the session has left.
    requireAuthority();
    onClose();
    if (route) navigate(route);
  }

  const advance = () => {
    settling.current = true;
    setStepIndex((index) => index + 1);
  };

  /**
   * A step button's click: ignored while a write runs, while a step has
   * just appeared, and as the second click of a double click.
   */
  const guarded = (handler: () => void) => (event: React.MouseEvent) => {
    if (event.detail > 1 || settling.current || inFlight.current) return;
    handler();
  };

  /** Start watching, from any step. */
  const startWatching = () =>
    run(async () => {
      if (step === "playback_preferences") {
        await savePlayback(true);
        requireAuthority();
        onClose();
      } else {
        await end();
      }
    });

  /** Next, on the playback step: save the choices, then the next step. */
  const next = () =>
    run(async () => {
      await savePlayback(false);
      requireAuthority();
      advance();
    });

  /** Not now: the step is dismissed; the last one shown ends the introduction. */
  const notNow = () =>
    run(async () => {
      if (tasks)
        void writeTask.mutateAsync({ id: step, state: "dismissed" }).catch(() => undefined);
      if (isLast) await end();
      else advance();
    });

  /** The watch history step leaves for the import; see WatchHistoryStepProps. */
  const leaveForImport = (route: string) => {
    if (settling.current || inFlight.current) return;
    void run(() => end(route));
  };

  async function skip() {
    if (requireAck) return;
    if (failed || mode === "replay") {
      if (!failed) onSkip?.();
      onClose();
      return;
    }
    setBusy(true);
    try {
      if (seen.current && !(await seen.current)) return;
      await progress.mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP, skipped: true });
      onSkip?.();
      onClose();
    } catch {
      setFailed(true);
    } finally {
      setBusy(false);
    }
  }

  const title = profile?.name
    ? t("web.onboarding.sheet.title", { server: serverName, name: profile.name })
    : t("web.onboarding.sheet.titleNoName", { server: serverName });
  const locked = busy || failed;
  const favorites = action("favorites");
  const history = action("watch_history");
  const heading =
    step === "favorites"
      ? t("web.onboarding.sheet.favoritesTitle")
      : step === "watch_history" && WATCH_HISTORY_STEP_TITLE
        ? t(WATCH_HISTORY_STEP_TITLE)
        : title;
  const stepCount =
    steps.length > 1
      ? t("web.ui.stepDialog.stepCount", { step: stepIndex + 1, total: steps.length })
      : null;
  // A later step is announced: its count and heading. The first one is read
  // as the dialog opens (its title, described by the count).
  const announcement = stepIndex !== Math.max(startIndex, 0) ? `${stepCount ?? ""} ${heading}` : "";

  // Nothing left to resume: finish the introduction, show nothing.
  const finishing = useRef(false);
  useEffect(() => {
    if (!nothingLeft || finishing.current) return;
    finishing.current = true;
    void completeIntroduction()
      .catch(() => undefined)
      .finally(onClose);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once, when opened with nothing left
  }, [nothingLeft]);
  if (nothingLeft) return null;

  return (
    <DialogPrimitive.Root
      open={!suspended}
      onOpenChange={(open) => {
        // Escape skips, like the close button; the scrim does nothing.
        if (!open && !busy) void skip();
      }}
    >
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="fixed inset-0 z-[70] flex items-center justify-center bg-black/70 p-4 backdrop-blur-xl">
          <DialogPrimitive.Content
            // One step has no count to describe it.
            {...(stepCount ? {} : { "aria-describedby": undefined })}
            onKeyDownCapture={(e) => {
              // A key held down repeats its click; only the first counts.
              if (e.repeat && (e.key === "Enter" || e.key === " ")) e.preventDefault();
            }}
            onOpenAutoFocus={(e) => {
              e.preventDefault();
              primaryRef.current?.focus();
            }}
            onPointerDownOutside={(e) => e.preventDefault()}
            className="bg-card border-border relative max-h-[85dvh] w-full max-w-lg overflow-y-auto rounded-2xl border p-6 shadow-2xl outline-none sm:p-7"
          >
            {requireAck ? null : (
              <button
                type="button"
                aria-label={t("web.onboarding.sheet.skip")}
                disabled={locked}
                onClick={() => void skip()}
                className="text-muted-foreground hover:text-foreground absolute end-3 top-3 rounded-md p-1.5 disabled:opacity-50"
              >
                <X className="size-4" aria-hidden="true" />
              </button>
            )}
            {stepCount ? (
              <DialogPrimitive.Description className="text-muted-foreground mb-1 text-xs font-medium">
                {stepCount}
              </DialogPrimitive.Description>
            ) : null}
            <p className="sr-only" aria-live="polite">
              {announcement}
            </p>
            <DialogPrimitive.Title className="pe-8 text-xl font-bold tracking-tight sm:text-2xl">
              {heading}
            </DialogPrimitive.Title>
            {step === "playback_preferences" ? (
              <>
                {sheet.welcome_message ? (
                  <p className="mt-2.5 text-sm leading-relaxed whitespace-pre-line">
                    {sheet.welcome_message}
                  </p>
                ) : null}
                <IntroPlaybackStep
                  qualitySpec={qualitySpec}
                  subtitleSpec={subtitleSpec}
                  quality={quality}
                  subtitles={subtitles}
                  onQuality={setQuality}
                  onSubtitles={setSubtitles}
                  disabled={locked}
                />
              </>
            ) : null}
            {step === "watch_history" ? (
              <WatchHistoryStep
                route={history?.route}
                busy={locked}
                primaryRef={primaryRef}
                onLeaveForImport={leaveForImport}
              />
            ) : null}
            {step === "favorites" ? (
              <p className="text-muted-foreground mt-2.5 flex items-center gap-2 text-sm">
                <Heart className="text-primary size-4 shrink-0" aria-hidden="true" />
                {t("web.onboarding.sheet.favorites")}
              </p>
            ) : null}

            {failed ? (
              <div role="alert" className="mt-5 flex flex-wrap items-center gap-3 text-sm">
                {t("web.onboarding.sheet.saveFailed")}
                <Button size="sm" variant="outline" onClick={() => window.location.reload()}>
                  {t("web.onboarding.sheet.reload")}
                </Button>
              </div>
            ) : null}

            <div className="mt-7 flex flex-wrap items-center justify-between gap-3">
              <Button
                variant="ghost"
                size="sm"
                disabled={locked}
                onClick={guarded(() => void notNow())}
                className="text-muted-foreground"
              >
                {t("web.onboarding.sheet.notNow")}
              </Button>
              <div className="flex flex-wrap items-center gap-2">
                {step === "playback_preferences" && isLast ? (
                  <Button
                    ref={primaryRef}
                    disabled={locked}
                    onClick={guarded(() => void startWatching())}
                  >
                    {t("web.onboarding.sheet.start")}
                  </Button>
                ) : (
                  <>
                    <Button
                      variant="outline"
                      disabled={locked}
                      onClick={guarded(() => void startWatching())}
                    >
                      {t("web.onboarding.sheet.start")}
                    </Button>
                    {step === "playback_preferences" ? (
                      <Button
                        ref={primaryRef}
                        disabled={locked}
                        onClick={guarded(() => void next())}
                      >
                        {t("web.onboarding.tour.next")}
                      </Button>
                    ) : null}
                    {step === "favorites" ? (
                      <Button
                        ref={primaryRef}
                        disabled={locked}
                        onClick={guarded(
                          () => void run(() => end(favorites?.route ?? "/taste-seed")),
                        )}
                      >
                        {t("web.onboarding.sheet.pickFavorites")}
                      </Button>
                    ) : null}
                  </>
                )}
              </div>
            </div>
          </DialogPrimitive.Content>
        </DialogPrimitive.Overlay>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}
