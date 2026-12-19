import { useEffect, useRef, useState } from "react";
import { Link, useNavigate } from "react-router";
import { Heart } from "lucide-react";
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
import { useEffectiveSettings, useSetSettingValue } from "@/hooks/queries/settingValues";
import { useT, type MessageKey } from "@/i18n";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { cn } from "@/lib/utils";

/** The step ID the web records as last_step when the sheet is shown. */
export const INTRODUCTION_STEP = "introduction";

const QUALITY_KEY = SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY;
const SUBTITLE_KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;

const SUBTITLE_LABELS: Record<string, MessageKey> = {
  auto: "web.onboarding.sheet.subtitles.auto",
  always: "web.onboarding.sheet.subtitles.always",
  off: "web.onboarding.sheet.subtitles.off",
};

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
   * the dialog closes, and the choices made so far wait here until it
   * shows again.
   */
  suspended?: boolean;
}

/**
 * The compact introduction: the welcome line, the quality limit and the
 * subtitle mode on one screen, with optional actions under it. "Start
 * watching" finishes the introduction, then saves the choices to the
 * canonical settings playback reads and answers the playback_preferences
 * task; "Skip" saves nothing. A replay writes no progress, since the
 * introduction is already done. A progress write that fails (a stale
 * validator, say) stops the sheet before anything is saved; only a reload
 * continues.
 */
export function IntroSheet({
  tourId,
  sheet,
  mode,
  tasks,
  onClose,
  onSkip,
  suspended = false,
}: IntroSheetProps) {
  const t = useT();
  const navigate = useNavigate();
  const { profile } = useAuth();
  const { serverName } = useBranding();
  const progress = useOnboardingProgress();
  const writeTask = useWriteOnboardingTask();
  const setSettingValue = useSetSettingValue();
  const primaryRef = useRef<HTMLButtonElement>(null);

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
  const favorites = sheet.actions?.find((action) => action.id === "favorites");
  // Without a subtitle language Silo can't tell which track "Always on" or
  // "Only for foreign audio" should show; point to where it is chosen.
  const subtitleLanguage = useEffectiveSettings({
    keys: [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE],
    enabled: subtitleSpec !== undefined,
  });
  const languageValue = subtitleLanguage.data?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.value;
  const needsSubtitleLanguage =
    subtitleLanguage.isSuccess && (typeof languageValue !== "string" || languageValue === "");
  const requireAck = sheet.require_ack === true;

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

  // The profile the sheet was opened for. Every write below goes to it, and
  // the sequence stops if the session has moved to another profile.
  const authority = useRef(captureProfileRequestContext());

  /**
   * The settings writes Start watching needs. A value the server couldn't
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

  // Start watching. With choices to save, in an order a failure at any step
  // can recover from:
  //  1. playback_preferences deferred: never weaker than a stored answer, so
  //     it only marks the choices as owed;
  //  2. the introduction completed, before any choice is saved, so a refused
  //     write (a stale validator) saves nothing;
  //  3. the choices, to the profile the sheet was opened for;
  //  4. playback_preferences answered.
  // If 3 or 4 fails, the task stays deferred and Home offers "Finish setting
  // up" next time; the sheet shows the error now. With nothing to save (both
  // choices are the values read), there is nothing to owe: only progress is
  // required, and the answer is best effort.
  async function finish(route?: string) {
    if (failed) return;
    setBusy(true);
    try {
      if (seen.current && !(await seen.current)) return;
      requireAuthority();
      const writes = pendingWrites();
      if (writes.length > 0 && tasks) {
        await writeTask.mutateAsync({ id: "playback_preferences", state: "deferred" });
      }
      if (mode !== "replay") {
        await progress.mutateAsync({
          tour_id: tourId,
          last_step: INTRODUCTION_STEP,
          completed: true,
        });
      }
      await saveChoices(writes);
      requireAuthority();
      if (tasks) {
        const answered = writeTask.mutateAsync({ id: "playback_preferences", state: "answered" });
        if (writes.length > 0) await answered;
        else void answered.catch(() => undefined);
      }
      // Nothing more for a profile the session has left.
      requireAuthority();
      onClose();
      if (route) navigate(route);
    } catch {
      setFailed(true);
    } finally {
      setBusy(false);
    }
  }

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

  return (
    <DialogPrimitive.Root
      open={!suspended}
      onOpenChange={(open) => {
        // Escape skips, like the Skip button; the scrim does nothing.
        if (!open && !busy) void skip();
      }}
    >
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="fixed inset-0 z-[70] flex items-center justify-center bg-black/70 p-4 backdrop-blur-xl">
          <DialogPrimitive.Content
            aria-describedby={undefined}
            onOpenAutoFocus={(e) => {
              e.preventDefault();
              primaryRef.current?.focus();
            }}
            onPointerDownOutside={(e) => e.preventDefault()}
            className="bg-card border-border max-h-[85dvh] w-full max-w-lg overflow-y-auto rounded-2xl border p-6 shadow-2xl outline-none sm:p-7"
          >
            <DialogPrimitive.Title className="text-xl font-bold tracking-tight sm:text-2xl">
              {title}
            </DialogPrimitive.Title>
            {sheet.welcome_message ? (
              <p className="mt-2.5 text-sm leading-relaxed whitespace-pre-line">
                {sheet.welcome_message}
              </p>
            ) : null}
            <p className="text-muted-foreground mt-2.5 text-sm leading-relaxed">
              {t("web.onboarding.sheet.intro")}
            </p>

            {qualitySpec ? (
              <fieldset className="mt-5" disabled={busy || failed}>
                <legend className="mb-2 text-sm font-medium">
                  {t("web.onboarding.sheet.qualityLabel")}
                </legend>
                <div className="bg-secondary inline-flex flex-wrap gap-1 rounded-lg p-1">
                  {(qualitySpec.options ?? []).map((option) => (
                    <ChoiceButton
                      key={option.value}
                      selected={quality === option.value}
                      onClick={() => setQuality(option.value)}
                    >
                      {option.value === "auto"
                        ? t("web.onboarding.sheet.qualityAuto")
                        : option.label}
                    </ChoiceButton>
                  ))}
                </div>
                {qualitySpec.device_override ? <DeviceOverrideNote /> : null}
              </fieldset>
            ) : null}

            {subtitleSpec ? (
              <fieldset className="mt-5" disabled={busy || failed}>
                <legend className="mb-2 text-sm font-medium">
                  {t("web.onboarding.sheet.subtitlesLabel")}
                </legend>
                <div className="grid gap-1.5" role="radiogroup">
                  {(subtitleSpec.options ?? []).map((option) => {
                    const label = SUBTITLE_LABELS[option.value];
                    const selected = subtitles === option.value;
                    return (
                      <button
                        key={option.value}
                        type="button"
                        role="radio"
                        aria-checked={selected}
                        onClick={() => setSubtitles(option.value)}
                        className={cn(
                          "flex items-center gap-3 rounded-lg px-3 py-2 text-start text-sm transition-colors",
                          selected ? "bg-secondary font-medium" : "hover:bg-secondary/50",
                        )}
                      >
                        <span
                          className={cn(
                            "grid size-4 shrink-0 place-items-center rounded-full border",
                            selected ? "border-primary" : "border-border",
                          )}
                          aria-hidden="true"
                        >
                          {selected && <span className="bg-primary size-2 rounded-full" />}
                        </span>
                        {label ? t(label) : option.label}
                      </button>
                    );
                  })}
                </div>
                {needsSubtitleLanguage && subtitles !== "off" ? (
                  <p className="text-muted-foreground mt-2 text-sm">
                    {t("web.onboarding.sheet.subtitleLanguageHint", {
                      link: (chunks) => (
                        <Link
                          to="/settings/subtitle-appearance"
                          className="text-foreground underline"
                        >
                          {chunks}
                        </Link>
                      ),
                    })}
                  </p>
                ) : null}
                {subtitleSpec.device_override ? <DeviceOverrideNote /> : null}
              </fieldset>
            ) : null}

            {favorites ? (
              <div className="border-border mt-5 flex flex-wrap items-center justify-between gap-3 rounded-xl border p-3">
                <p className="flex items-center gap-2 text-sm">
                  <Heart className="text-primary size-4 shrink-0" aria-hidden="true" />
                  {t("web.onboarding.sheet.favorites")}
                </p>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy}
                  onClick={() => void finish(favorites.route ?? "/taste-seed")}
                >
                  {t("web.onboarding.sheet.pickFavorites")}
                </Button>
              </div>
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
              {requireAck ? (
                <span />
              ) : (
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={busy || failed}
                  onClick={() => void skip()}
                  className="text-muted-foreground"
                >
                  {t("web.onboarding.sheet.skip")}
                </Button>
              )}
              <Button ref={primaryRef} disabled={busy || failed} onClick={() => void finish()}>
                {t("web.onboarding.sheet.start")}
              </Button>
            </div>
          </DialogPrimitive.Content>
        </DialogPrimitive.Overlay>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}

/** This device keeps its own value, which the profile-wide choice won't change. */
function DeviceOverrideNote() {
  const t = useT();
  return (
    <p className="text-muted-foreground mt-2 text-sm">
      {t("web.onboarding.sheet.deviceOverride", {
        link: (chunks) => (
          <Link to="/settings/devices" className="text-foreground underline">
            {chunks}
          </Link>
        ),
      })}
    </p>
  );
}

function ChoiceButton({
  selected,
  onClick,
  children,
}: {
  selected: boolean;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      aria-pressed={selected}
      onClick={onClick}
      className={cn(
        "rounded-md px-3.5 py-1.5 text-sm font-medium transition-colors",
        selected
          ? "bg-card text-foreground shadow-sm"
          : "text-muted-foreground hover:text-foreground",
      )}
    >
      {children}
    </button>
  );
}
