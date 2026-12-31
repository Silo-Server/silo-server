import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { onlineManager, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router";
import {
  Bell,
  CalendarDays,
  ExternalLink,
  Headphones,
  Heart,
  MonitorSmartphone,
  Play,
  Plug,
  Sparkles,
  Subtitles,
  Users,
  Wand2,
} from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { Dialog as DialogPrimitive } from "radix-ui";
import type { OnboardingFlow, OnboardingStep, OnboardingStepLink } from "@/api/v2/onboarding";
import { getProfileToken } from "@/api/client";
import type { Profile } from "@/api/types";
import {
  ChooseSubtitleLanguageDialog,
  ChooseSubtitleLanguageNote,
} from "@/components/settings/ChooseSubtitleLanguageDialog";
import { Button } from "@/components/ui/button";
import { useAuth } from "@/hooks/useAuth";
import { useOnboardingProgress } from "@/hooks/queries/onboarding";
import { usePrefetchTasteSeedItems } from "@/hooks/queries/tasteSeed";
import { useUpdateProfile, type ProfileUpdate } from "@/hooks/queries/profiles";
import { settingValueFromString } from "@/hooks/queries/admin/users";
import {
  invalidateSettingValueQueries,
  isDefinitiveSettingMutationRejection,
  useSetSettingValue,
  useStoredSettingValues,
  type SettingIdentity,
} from "@/hooks/queries/settingValues";
import {
  reportOfflineSettingFailure,
  SettingWriteOfflineError,
  useShowThenSave,
} from "@/hooks/queries/settingWriteOffline";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { alwaysOnNeedsLanguage } from "@/lib/subtitleBehavior";
import { cn } from "@/lib/utils";
import { storage } from "@/utils/storage";
import { useT } from "@/i18n";

/**
 * Renders the server-driven first-run tour as a modal overlay. The step
 * list comes from /onboarding/flow (already filtered per server and
 * profile); this component renders the kinds it knows and silently skips
 * anything else — that skip is the forward-compatibility contract.
 */

// Step kinds this client understands. A manifest step whose kind isn't
// listed here is dropped at render time, never an error.
const KNOWN_KINDS = new Set(["welcome", "feature_card", "setting_choice", "handoff"]);

const ILLUSTRATIONS: Record<string, LucideIcon> = {
  welcome: Sparkles,
  watchlist: Heart,
  "watch-together": Users,
  audiobooks: Headphones,
  requests: Wand2,
  recommendations: Sparkles,
  calendar: CalendarDays,
  playback: Play,
  subtitles: Subtitles,
  notifications: Bell,
  apps: MonitorSmartphone,
  jellyfin: Plug,
};

interface TourHostProps {
  flow: OnboardingFlow;
  resumeStep?: string;
  onDone: () => void;
}

export function TourHost({ flow, resumeStep, onDone }: TourHostProps) {
  const steps = useMemo(() => flow.steps.filter((s) => KNOWN_KINDS.has(s.kind)), [flow.steps]);
  // A saved step can be absent on this device or after a feature was disabled.
  // Replaying from Settings passes no step and always starts at the beginning.
  const [stepId, setStepId] = useState(resumeStep);
  const index = Math.max(
    0,
    steps.findIndex((step) => step.id === stepId),
  );
  const progress = useOnboardingProgress();
  const navigate = useNavigate();
  const [saveFailed, setSaveFailed] = useState(false);
  const t = useT();
  const primaryRef = useRef<HTMLButtonElement>(null);
  const syncProfileField = useProfileFieldSync();

  const step = steps[index];
  usePrefetchTasteSeedItems(step?.kind === "handoff" && step.route === "/taste-seed");

  const finish = useCallback(
    async (opts: { skipped: boolean; route?: string }) => {
      try {
        await progress.mutateAsync({
          tour_id: flow.tour_id,
          last_step: step?.id ?? "",
          completed: !opts.skipped,
          skipped: opts.skipped,
        });
        onDone();
        if (opts.route) {
          navigate(opts.route);
        }
      } catch {
        setSaveFailed(true);
      }
    },
    [progress, flow.tour_id, step, onDone, navigate],
  );

  const goToStep = useCallback(
    async (nextIndex: number) => {
      const nextStep = steps[nextIndex];
      if (!nextStep) {
        finish({ skipped: false });
        return;
      }
      try {
        await progress.mutateAsync({ tour_id: flow.tour_id, last_step: nextStep.id });
        setStepId(nextStep.id);
      } catch {
        setSaveFailed(true);
      }
    },
    [steps, finish, progress, flow.tour_id],
  );

  // Server sent nothing we can render — mark done (in an effect, not during
  // render) so we never loop back into an empty tour.
  useEffect(() => {
    if (!step) {
      finish({ skipped: false });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- finish is stable enough for this one-shot; re-running on step change is the point
  }, [step]);

  // The buttons are disabled while a step saves, which drops focus to <body>.
  // Once the next step shows, put it back on the primary button.
  const pending = progress.isPending;
  useEffect(() => {
    if (pending) return;
    const active = document.activeElement;
    if (active === null || active === document.body) primaryRef.current?.focus();
  }, [index, pending]);

  if (saveFailed)
    return (
      <div role="alert">
        {/* eslint-disable-next-line formatjs/no-literal-string-in-jsx -- the space between the message and the button */}
        {t("web.onboarding.tour.saveFailed")}{" "}
        <Button onClick={() => window.location.reload()}>
          {t("web.onboarding.tour.reloadTour")}
        </Button>
      </div>
    );
  if (!step) return null;

  const isLast = index === steps.length - 1;

  // Radix Dialog traps focus in the tour and hides the app behind it from
  // assistive tech. It portals to <body>: an ancestor in the app layout
  // creates a fixed-position containing block, which would pin inset-0 to the
  // content pane and leave the sidebar un-scrimmed and un-blurred. Escape
  // skips the tour, like the Skip button; a press on the scrim does nothing.
  return (
    <DialogPrimitive.Root
      open
      onOpenChange={(open) => {
        if (!open && !progress.isPending) finish({ skipped: true });
      }}
    >
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay
          data-page-dim="70"
          className="fixed inset-0 z-[70] flex items-center justify-center bg-black/70 p-4 backdrop-blur-xl"
        >
          <DialogPrimitive.Content
            aria-describedby={undefined}
            onOpenAutoFocus={(e) => {
              e.preventDefault();
              primaryRef.current?.focus();
            }}
            onPointerDownOutside={(e) => e.preventDefault()}
            className="bg-card border-border max-h-[85dvh] w-full max-w-lg overflow-y-auto rounded-2xl border p-6 shadow-2xl outline-none sm:p-7"
          >
            <DialogPrimitive.Title className="sr-only">
              {t("web.onboarding.tour.label")}
            </DialogPrimitive.Title>
            <StepBody step={step} syncProfileField={syncProfileField} />

            <div className="mt-7 flex flex-wrap items-center justify-between gap-3">
              <Button
                variant="ghost"
                disabled={progress.isPending}
                size="sm"
                onClick={() => finish({ skipped: true })}
                className="text-muted-foreground shrink-0"
              >
                {t("web.onboarding.tour.skip")}
              </Button>
              <div className="flex min-w-0 items-center gap-4">
                {/* Pips are decorative; on phones they'd crowd the buttons out. */}
                <div className="hidden items-center gap-1.5 sm:flex" aria-hidden="true">
                  {steps.map((s, i) => (
                    <span
                      key={s.id}
                      className={cn(
                        "h-1.5 rounded-full transition-all",
                        i === index ? "bg-primary w-4" : "bg-secondary w-1.5",
                      )}
                    />
                  ))}
                </div>
                <div className="flex shrink-0 gap-2">
                  {index > 0 && (
                    <Button
                      variant="outline"
                      size="sm"
                      disabled={progress.isPending}
                      onClick={() => goToStep(index - 1)}
                    >
                      {t("common.back")}
                    </Button>
                  )}
                  {step.kind === "handoff" ? (
                    <Button
                      ref={primaryRef}
                      size="sm"
                      disabled={progress.isPending}
                      onClick={() => finish({ skipped: false, route: step.route })}
                    >
                      {step.title ?? t("web.onboarding.tour.finish")}
                    </Button>
                  ) : (
                    <Button
                      ref={primaryRef}
                      size="sm"
                      disabled={progress.isPending}
                      onClick={() => goToStep(index + 1)}
                    >
                      {isLast
                        ? t("common.done")
                        : index === 0
                          ? t("web.onboarding.tour.showMe")
                          : t("web.onboarding.tour.next")}
                    </Button>
                  )}
                </div>
              </div>
            </div>
          </DialogPrimitive.Content>
        </DialogPrimitive.Overlay>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}

type SyncProfileField = (field: string) => (updated: Profile) => void;

/**
 * Applies a tour step's saved profile field to the active profile. A step can
 * unmount while its save is in flight, so this lives with the tour, not the
 * step. Each field takes the response of its newest pick that saved, and only
 * that field is copied, so one step's response can't undo another's. A
 * response for a profile that is no longer selected is dropped.
 */
function useProfileFieldSync(): SyncProfileField {
  const { selectProfile } = useAuth();
  const latest = useRef(selectProfile);
  useLayoutEffect(() => {
    latest.current = selectProfile;
  }, [selectProfile]);
  const picks = useRef(new Map<string, { picked: number; applied: number }>());
  return useCallback((field) => {
    const entry = picks.current.get(field) ?? { picked: 0, applied: 0 };
    picks.current.set(field, entry);
    const pick = ++entry.picked;
    return (updated) => {
      // The tour may have closed and the profile been edited or another one
      // picked since, so build on the live stored profile, not the last one
      // the tour saw.
      const live = readStoredProfile();
      const liveId = storage.get(storage.KEYS.PROFILE_ID);
      if (pick < entry.applied || liveId !== updated.id || live?.id !== updated.id) return;
      entry.applied = pick;
      const value = (updated as unknown as Record<string, unknown>)[field];
      latest.current({ ...live, [field]: value }, getProfileToken() ?? undefined);
    };
  }, []);
}

function readStoredProfile(): Profile | null {
  const raw = storage.get(storage.KEYS.CURRENT_PROFILE);
  if (!raw) return null;
  try {
    return JSON.parse(raw) as Profile;
  } catch {
    return null;
  }
}

function StepBody({
  step,
  syncProfileField,
}: {
  step: OnboardingStep;
  syncProfileField: SyncProfileField;
}) {
  const Icon = ILLUSTRATIONS[step.illustration ?? ""] ?? Sparkles;

  return (
    <div>
      <div className="bg-secondary mb-5 grid size-12 place-items-center rounded-xl">
        <Icon className="text-foreground size-6" aria-hidden="true" />
      </div>
      {step.title && <h2 className="text-xl font-bold tracking-tight sm:text-2xl">{step.title}</h2>}
      {step.body && (
        <p className="text-muted-foreground mt-2.5 text-sm leading-relaxed">{step.body}</p>
      )}
      {step.kind === "setting_choice" && step.setting && (
        <div className="border-border bg-popover mt-5 rounded-xl border p-4">
          {/* One instance per step: each starts from its own field, and a late
              rollback from an earlier step can't land on this one. */}
          <SettingControl key={step.id} step={step} syncProfileField={syncProfileField} />
        </div>
      )}
      {step.links && step.links.length > 0 && (
        <div className="mt-5 flex flex-col gap-2 sm:flex-row sm:flex-wrap">
          {step.links.map((link) => (
            <StoreLink key={link.url} link={link} />
          ))}
        </div>
      )}
    </div>
  );
}

/**
 * Store links render as badge-style buttons with the store's brand mark,
 * inferred from the URL host so the server contract stays icon-free. Other
 * links fall back to a plain external-link button.
 */
function StoreLink({ link }: { link: OnboardingStepLink }) {
  const t = useT();
  const brand = link.url.includes("apple.com")
    ? {
        Icon: AppleLogo,
        eyebrow: link.url.includes("testflight")
          ? t("web.onboarding.tour.testFlightBeta")
          : "App Store",
      }
    : link.url.includes("play.google.com")
      ? { Icon: GooglePlayLogo, eyebrow: "Google Play" }
      : null;

  if (!brand) {
    return (
      <Button variant="outline" size="sm" asChild className="max-w-full">
        <a href={link.url} target="_blank" rel="noopener noreferrer">
          <span className="truncate">{link.label}</span>
          <ExternalLink className="ms-1.5 size-3.5 shrink-0" aria-hidden="true" />
        </a>
      </Button>
    );
  }

  return (
    <a
      href={link.url}
      target="_blank"
      rel="noopener noreferrer"
      className="border-border bg-popover hover:bg-secondary focus-visible:ring-ring flex max-w-full items-center gap-3 rounded-xl border px-4 py-2.5 transition-colors focus-visible:ring-2 focus-visible:outline-none"
    >
      <brand.Icon className="size-6 shrink-0" aria-hidden="true" />
      <span className="min-w-0">
        <span className="text-muted-foreground block text-[0.625rem] leading-tight tracking-wide uppercase">
          {brand.eyebrow}
        </span>
        <span className="block truncate text-sm leading-tight font-semibold">{link.label}</span>
      </span>
    </a>
  );
}

/** Apple logo mark (brand shape, rendered in the current text color). */
function AppleLogo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" fill="currentColor" className={className} aria-hidden="true">
      <path d="M17.05 20.28c-.98.95-2.05.8-3.08.35-1.09-.46-2.09-.48-3.24 0-1.44.62-2.2.44-3.06-.35C2.79 15.25 3.51 7.59 9.05 7.31c1.35.07 2.29.74 3.08.8 1.18-.24 2.31-.93 3.57-.84 1.51.12 2.65.72 3.4 1.8-3.12 1.87-2.38 5.98.48 7.13-.57 1.5-1.31 2.99-2.54 4.09zM12.03 7.25c-.15-2.23 1.66-4.07 3.74-4.25.29 2.58-2.34 4.5-3.74 4.25z" />
    </svg>
  );
}

/** Google Play logo mark (brand shape, rendered in the current text color). */
function GooglePlayLogo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" fill="currentColor" className={className} aria-hidden="true">
      <path d="M3.61 1.81c-.36.38-.57.97-.57 1.73v16.92c0 .76.21 1.35.57 1.73l.09.08 9.48-9.48v-.22L3.7 1.72l-.09.09z" />
      <path d="M16.34 15.95l-3.16-3.16v-.22l3.16-3.16.07.04 3.74 2.13c1.07.6 1.07 1.6 0 2.21l-3.74 2.12-.07.04z" />
      <path d="M16.41 15.91l-3.23-3.23-9.57 9.57c.35.37 .93.42 1.59.05l11.21-6.39z" />
      <path d="M16.41 8.45L5.2 2.07c-.66-.38-1.24-.33-1.59.05l9.57 9.56 3.23-3.23z" />
    </svg>
  );
}

/** The profile update reports its own errors, except a refusal that never reached it. */
function profileChangeUnsaved(error: unknown) {
  return reportOfflineSettingFailure(error) || isDefinitiveSettingMutationRejection(error);
}

/** The tour saves to the profile, so it reads what the profile itself holds. */
const PROFILE_SCOPE: SettingIdentity = { scope: "profile" };
const SUBTITLE_KEYS = [
  SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
] as const;

/**
 * A setting_choice writes through the same APIs the settings screens use,
 * dispatched on the spec's target. Saves are immediate — by the end of the
 * tour the account is genuinely configured.
 */
function SettingControl({
  step,
  syncProfileField,
}: {
  step: OnboardingStep;
  syncProfileField: SyncProfileField;
}) {
  const spec = step.setting!;
  const { profile } = useAuth();
  const updateProfile = useUpdateProfile();
  const setSettingValue = useSetSettingValue();

  const currentValue =
    spec.target === "profile_field" && profile
      ? ((profile as unknown as Record<string, unknown>)[spec.key] as string | undefined)
      : undefined;
  const setsSubtitleMode = spec.target === "profile_field" && spec.key === "subtitle_mode";
  // Read again for subtitles: the signed-in profile can predate a change made in Settings.
  const stored = useStoredSettingValues({
    keys: SUBTITLE_KEYS,
    identity: PROFILE_SCOPE,
    enabled: setsSubtitleMode && profile !== null,
  });
  // Other steps skip this read, but could still see its cached answer. A failed
  // read keeps an older one, so it counts as unknown.
  const saved = setsSubtitleMode && !stored.isError ? stored.data : undefined;
  const storedValue =
    saved && ((saved[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE] as string | undefined) ?? spec.default);
  // What was picked here, or null to show what is stored.
  const [picked, setPicked] = useState<string | null>(null);
  const value = picked ?? storedValue ?? (currentValue || spec.default || "");
  const showThenSave = useShowThenSave(null, stored);

  const queryClient = useQueryClient();
  const noteId = useId();
  const [choosingLanguage, setChoosingLanguage] = useState(false);
  // Always on asks when this couldn't be read; the note needs to know.
  const subtitleLanguage = saved?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE];
  // The cached language can have been cleared since, so Always on waits for the
  // re-read. The current choice stays enabled, which keeps focus on it.
  const waits = (option: string) =>
    stored.isLoading ||
    (setsSubtitleMode && stored.isFetching && option === "always" && option !== value);
  const needsLanguage =
    saved !== undefined && !choosingLanguage && alwaysOnNeedsLanguage(value, subtitleLanguage);

  /** Saves profile fields in one request, refused unsent while offline. */
  async function saveProfileFields(id: string, body: ProfileUpdate) {
    // Refused like a setting write, so the choice can't be replayed later or
    // land after a failure was shown.
    if (!onlineManager.isOnline()) throw new SettingWriteOfflineError();
    const sync = Object.keys(body).map(syncProfileField);
    const refresh = () =>
      setsSubtitleMode
        ? invalidateSettingValueQueries(queryClient, PROFILE_SCOPE, SUBTITLE_KEYS[0])
        : undefined;
    try {
      const updated = await updateProfile.mutateAsync({ id, body });
      sync.forEach((apply) => apply(updated));
    } catch (error) {
      // It may have saved, so read what the server holds.
      if (!isDefinitiveSettingMutationRejection(error)) await refresh();
      throw error;
    }
    await refresh();
  }

  /** Rejects when the save failed, which keeps the language list open. */
  async function chooseAlwaysOn(language: string) {
    if (!profile) return;
    const saving = saveProfileFields(profile.id, {
      subtitle_language: language,
      subtitle_mode: "always",
    });
    showThenSave({
      key: spec.key,
      value: "always",
      previous: value,
      show: setPicked,
      save: () => saving,
      unsaved: profileChangeUnsaved,
      reconcile: () => setPicked(null),
    });
    await saving;
  }

  function choose(next: string) {
    // Already chosen, and whether it needs a language is being read again.
    if (setsSubtitleMode && stored.isFetching && next === value) return;
    if (profile && setsSubtitleMode && alwaysOnNeedsLanguage(next, subtitleLanguage)) {
      setChoosingLanguage(true);
    } else {
      save(next);
    }
  }

  function save(next: string) {
    if (spec.target === "profile_field") {
      if (!profile) {
        setPicked(next);
        return;
      }
      showThenSave({
        key: spec.key,
        value: next,
        previous: value,
        show: setPicked,
        save: (v) => saveProfileFields(profile.id, { [spec.key]: v }),
        unsaved: profileChangeUnsaved,
        reconcile: setsSubtitleMode ? () => setPicked(null) : undefined,
      });
      return;
    }
    // "setting" and "device_setting" write the same canonical mutation; they
    // differ only in the scope the value is stored at.
    const identity: SettingIdentity =
      spec.target === "device_setting" ? { scope: "profile_device" } : PROFILE_SCOPE;
    showThenSave({
      key: spec.key,
      value: next,
      previous: value,
      show: setPicked,
      // mutateAsync settles each save on its own; mutate's per-call callbacks
      // run only for the newest call, so an earlier save that landed would be
      // missed.
      save: (v) =>
        setSettingValue.mutateAsync({
          key: spec.key as SettingKey,
          value: settingValueFromString(spec.key, v),
          identity,
        }),
    });
  }

  if (spec.control === "segmented") {
    return (
      <div className="bg-secondary inline-flex gap-1 rounded-lg p-1">
        {(spec.options ?? []).map((opt) => (
          <button
            key={opt.value}
            type="button"
            onClick={() => save(opt.value)}
            className={cn(
              "rounded-md px-3.5 py-1.5 text-sm font-medium transition-colors",
              value === opt.value
                ? "bg-card text-foreground shadow-sm"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {opt.label}
          </button>
        ))}
      </div>
    );
  }

  // "select" (and any unrecognized control) renders as a radio-style list —
  // full labels matter more than compactness inside the tour.
  return (
    <div className="grid gap-1.5">
      <ChooseSubtitleLanguageDialog
        open={choosingLanguage}
        onChoose={chooseAlwaysOn}
        onClose={() => setChoosingLanguage(false)}
      />
      {(spec.options ?? []).map((opt) => (
        <button
          key={opt.value}
          type="button"
          disabled={waits(opt.value)}
          aria-describedby={needsLanguage && opt.value === value ? noteId : undefined}
          onClick={() => choose(opt.value)}
          className={cn(
            "flex items-center gap-3 rounded-lg px-3 py-2 text-start text-sm transition-colors",
            value === opt.value ? "bg-secondary font-medium" : "hover:bg-secondary/50",
          )}
        >
          <span
            className={cn(
              "grid size-4 shrink-0 place-items-center rounded-full border",
              value === opt.value ? "border-primary" : "border-border",
            )}
            aria-hidden="true"
          >
            {value === opt.value && <span className="bg-primary size-2 rounded-full" />}
          </span>
          {opt.label}
        </button>
      ))}
      {needsLanguage && <ChooseSubtitleLanguageNote id={noteId} />}
    </div>
  );
}
