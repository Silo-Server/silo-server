import { useEffect, useState } from "react";

import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useHWAccelDetection, type HWAccelInfo } from "@/hooks/queries/admin/system";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { readGraphicsCard, type GraphicsCard } from "@/pages/admin-settings/playbackSettings.utils";
import {
  MARKER_MODE_KEY,
  markerSources,
  useMarkerSourceDraft,
} from "@/pages/admin-settings/useMarkerSourceDraft";

import { Choice, Question } from "./Choice";
import { GraphicsCardCheck } from "./GraphicsCardCheck";
import { DOWNLOAD_COPIES_KEY, DOWNLOADS_KEY, FOUR_K_KEY } from "./questionKeys";
import { SetupForm, SetupHeading, SetupPage, SetupProblem } from "./SetupFrame";

const ACCEL_KEY = "playback.hw_accel";
const TRANSCODE_KEY = "playback.transcode_enabled";

const RECHECK_MS = 5_000;

/** Looks again while a card is missing, so a fix shows without a reload. */
function recheck(latest: HWAccelInfo): number | false {
  const { state } = readGraphicsCard(latest);
  return state === "blocked" || state === "none" ? RECHECK_MS : false;
}

/**
 * Whether this server can convert video well, and what it may do with that.
 * The answers stay staged in `form`, and are saved when the last step ends setup.
 */
export function PlaybackScreen({
  form,
  shown,
  onBack,
  onDone,
  onUnanswered,
}: {
  form: ReturnType<typeof useSettingsForm>;
  /** Whether this screen is the one on show; it stays mounted behind later ones. */
  shown: boolean;
  onBack: () => void;
  onDone: () => void;
  /** Whether the 4K question is asked and still waits for its answer. */
  onUnanswered: (unanswered: boolean) => void;
}) {
  const t = useT();
  const settings = useAdminServerSettings().data;
  const downloads = form.getValue(DOWNLOADS_KEY) === "true";
  // Converted downloads need the card and the 4K answer too, and don't stop
  // when converting for playback is off.
  const converts =
    settings?.[TRANSCODE_KEY] !== "false" ||
    (downloads && form.getValue(DOWNLOAD_COPIES_KEY) === "true");
  const software = settings?.[ACCEL_KEY] === "none";
  const check = useHWAccelDetection(
    settings !== undefined && converts && !software,
    shown ? recheck : undefined,
  );
  const card: GraphicsCard | undefined = software
    ? { state: "decided" }
    : check.data && readGraphicsCard(check.data);
  const ready = card?.state === "ready";

  const [answer, setAnswer] = useState<boolean>();
  const [submitted, setSubmitted] = useState(false);
  const markers = useMarkerSourceDraft(form);

  // Allowed is what a new server starts on. Only a card that passed its test
  // makes that a good answer to give for someone.
  const allowed = form.getPersistedValue(FOUR_K_KEY) !== "false";
  const fourK = answer ?? (allowed ? ready || undefined : false);
  const asksFourK = converts && form.envVar(FOUR_K_KEY) === undefined;

  const unanswered = asksFourK && fourK === undefined;
  useEffect(() => onUnanswered(unanswered), [unanswered, onUnanswered]);

  const sources = markerSources(form.getValue(MARKER_MODE_KEY));

  function answerFourK(allow: boolean) {
    setAnswer(allow);
    if (allow === allowed) form.resetValue(FOUR_K_KEY);
    else form.setValue(FOUR_K_KEY, String(allow));
  }

  /** Online lookups alone; whether this server detects its own stays as it is. */
  function setOnlineLookups(on: boolean) {
    if (sources.local) markers.setMarkerMode(on ? "both" : "local");
    else markers.setMarkerMode(on ? "online" : "off");
  }

  /** Without converted copies, a phone could only save files it can already play. */
  function setDownloads(on: boolean) {
    form.setValue(DOWNLOADS_KEY, String(on));
    if (on) form.setValue(DOWNLOAD_COPIES_KEY, "true");
    else form.resetValue(DOWNLOAD_COPIES_KEY);
  }

  function next() {
    setSubmitted(true);
    // Keeps what was filled in here, whatever the card does from now on.
    setAnswer(fourK);
    if (!unanswered) onDone();
    else document.getElementById("setup-4k-allow")?.focus();
  }

  if (form.loadError) {
    return (
      <SetupProblem
        step="playback"
        title={t("web.setup.choices.loadFailed")}
        onRetry={() => void form.retryLoad()}
      />
    );
  }

  const lit = [ready, sources.online, downloads].filter(Boolean).length;

  return (
    <SetupPage
      step="playback"
      words={card?.state === "ready" && card.vendor ? [card.vendor] : []}
      progress={lit / 3}
    >
      <SetupHeading
        title={t("web.setup.playback.heading")}
        lede={converts ? t("web.setup.playback.about") : undefined}
      />
      {form.isPending ? (
        <div role="status" aria-label={t("common.loading")} className="space-y-4">
          <Skeleton className="h-28 w-full rounded-xl" />
          <Skeleton className="h-24 w-full rounded-xl" />
          <Skeleton className="h-24 w-full rounded-xl" />
        </div>
      ) : (
        <SetupForm
          busy={false}
          onSubmit={next}
          actions={
            <>
              <Button type="submit" size="lg">
                {t("web.ui.continue")}
              </Button>
              <Button type="button" size="lg" variant="ghost" onClick={onBack}>
                {t("common.back")}
              </Button>
            </>
          }
        >
          {converts ? (
            <GraphicsCardCheck check={check} card={card} env={form.envVar(ACCEL_KEY)} />
          ) : null}

          <ul className="setup-list">
            {asksFourK ? (
              <Question
                id="setup-4k-allow"
                title={t("web.setup.playback.fourK.title")}
                allow={t("web.setup.playback.fourK.allow")}
                deny={t("web.setup.playback.fourK.deny")}
                answer={fourK}
                error={submitted && unanswered ? t("web.setup.playback.fourK.required") : undefined}
                onAnswer={answerFourK}
              >
                <p>{t("web.setup.playback.fourK.about")}</p>
                {ready ? <p>{t("web.setup.playback.fourK.withCard")}</p> : null}
                {card && !ready ? <p>{t("web.setup.playback.fourK.withoutCard")}</p> : null}
                <p>{t("web.setup.playback.fourK.ifNot")}</p>
              </Question>
            ) : null}
            <Choice
              id="setup-online"
              label={t("web.setup.choices.onlineLabel")}
              checked={sources.online}
              disabled={form.envVar(MARKER_MODE_KEY) !== undefined}
              onChange={setOnlineLookups}
            >
              <p>{t("web.setup.choices.onlineDescription")}</p>
            </Choice>
            <Choice
              id="setup-downloads"
              label={t("web.admin.settings.downloads.enabled.label")}
              checked={downloads}
              disabled={form.envVar(DOWNLOADS_KEY) !== undefined}
              onChange={setDownloads}
            >
              <p>{t("web.setup.playback.downloadsDescription")}</p>
            </Choice>
          </ul>
        </SetupForm>
      )}
    </SetupPage>
  );
}
