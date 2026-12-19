import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import { Heart } from "lucide-react";
import { Dialog as DialogPrimitive } from "radix-ui";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { Button } from "@/components/ui/button";
import { useBranding } from "@/hooks/useBranding";
import { useAuth } from "@/hooks/useAuth";
import { useOnboardingProgress, useWriteOnboardingTask } from "@/hooks/queries/onboarding";
import { useUpdateProfile } from "@/hooks/queries/profiles";
import { useT, type MessageKey } from "@/i18n";
import { cn } from "@/lib/utils";
import { useProfileFieldSync } from "./profileFieldSync";

/** The step ID the web records as last_step when the sheet is shown. */
export const INTRODUCTION_STEP = "introduction";

const QUALITY_FIELD = "quality_preference";
const SUBTITLE_FIELD = "subtitle_mode";

const SUBTITLE_LABELS: Record<string, MessageKey> = {
  auto: "web.onboarding.sheet.subtitles.auto",
  always: "web.onboarding.sheet.subtitles.always",
  off: "web.onboarding.sheet.subtitles.off",
};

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
  onClose: () => void;
  /** Runs after Skip, so a caller can retire what offered the sheet. */
  onSkip?: () => void;
}

/**
 * The compact introduction: the welcome line, the quality limit and the
 * subtitle mode on one screen, with optional actions under it. "Start
 * watching" saves the choices, finishes the introduction and answers the
 * playback_preferences task; "Skip" saves nothing. A replay writes no
 * progress, since the introduction is already done.
 */
export function IntroSheet({ tourId, sheet, mode, onClose, onSkip }: IntroSheetProps) {
  const t = useT();
  const navigate = useNavigate();
  const { profile } = useAuth();
  const { serverName } = useBranding();
  const progress = useOnboardingProgress();
  const writeTask = useWriteOnboardingTask();
  const updateProfile = useUpdateProfile();
  const syncProfileField = useProfileFieldSync();
  const primaryRef = useRef<HTMLButtonElement>(null);

  const settings = sheet.settings ?? [];
  const qualitySpec = settings.find((spec) => spec.key === QUALITY_FIELD);
  const subtitleSpec = settings.find((spec) => spec.key === SUBTITLE_FIELD);
  const initial = useRef({
    quality: qualitySpec?.value ?? "",
    subtitles: subtitleSpec?.value ?? "",
  });
  const [quality, setQuality] = useState(initial.current.quality);
  const [subtitles, setSubtitles] = useState(initial.current.subtitles);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  const favorites = sheet.actions?.find((action) => action.id === "favorites");
  const requireAck = sheet.require_ack === true;

  // Record that the sheet was shown, so leaving without an answer reads as
  // interrupted (and earns the Home card) rather than as never seen.
  const seen = useRef<Promise<unknown> | null>(null);
  useEffect(() => {
    if (mode !== "first" || seen.current) return;
    seen.current = progress
      .mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP })
      .catch(() => undefined);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once per sheet
  }, []);

  async function finish(route?: string) {
    setBusy(true);
    try {
      const body: Record<string, string> = {};
      if (qualitySpec && quality !== initial.current.quality) body[QUALITY_FIELD] = quality;
      if (subtitleSpec && subtitles !== initial.current.subtitles) body[SUBTITLE_FIELD] = subtitles;
      if (profile && Object.keys(body).length > 0) {
        const updated = await updateProfile.mutateAsync({ id: profile.id, body });
        for (const field of Object.keys(body)) syncProfileField(field)(updated);
      }
      await seen.current;
      if (mode !== "replay") {
        await progress.mutateAsync({
          tour_id: tourId,
          last_step: INTRODUCTION_STEP,
          completed: true,
        });
      }
      // The answer is a convenience for other devices; the choices are saved.
      writeTask.mutate({ id: "playback_preferences", state: "answered" });
      onClose();
      if (route) navigate(route);
    } catch {
      setFailed(true);
      setBusy(false);
    }
  }

  async function skip() {
    if (requireAck) return;
    if (mode === "replay") {
      onSkip?.();
      onClose();
      return;
    }
    setBusy(true);
    try {
      await seen.current;
      await progress.mutateAsync({ tour_id: tourId, last_step: INTRODUCTION_STEP, skipped: true });
      onSkip?.();
      onClose();
    } catch {
      setFailed(true);
      setBusy(false);
    }
  }

  const title = profile?.name
    ? t("web.onboarding.sheet.title", { server: serverName, name: profile.name })
    : t("web.onboarding.sheet.titleNoName", { server: serverName });

  return (
    <DialogPrimitive.Root
      open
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
              <fieldset className="mt-5">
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
              </fieldset>
            ) : null}

            {subtitleSpec ? (
              <fieldset className="mt-5">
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
