import { useState, type ReactNode } from "react";

import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { MobilePushPrivacyDisclosure } from "@/components/notifications/MobilePushPrivacyDisclosure";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { MARKER_SHARING_DISCLOSURE_KEY } from "@/lib/markers";
import {
  MARKER_LAZY_PLAYBACK_KEY,
  MARKER_MODE_KEY,
  markerSources,
  useMarkerSourceDraft,
} from "@/pages/admin-settings/useMarkerSourceDraft";

import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";

import { SetupForm, SetupHeading, SetupPage, SetupProblem } from "./SetupFrame";

const NAME_KEY = "branding.server_name";
const DEFAULT_NAME = "Silo";
const SHARE_KEY = "markers.share_by_default";
const PUSH_KEYS = [
  "notifications.apple_push_delivery_enabled",
  "notifications.android_push_delivery_enabled",
] as const;
const KEYS = [
  NAME_KEY,
  MARKER_MODE_KEY,
  MARKER_LAZY_PLAYBACK_KEY,
  "markers.online_storage",
  SHARE_KEY,
  ...PUSH_KEYS,
];

/** The last questions. Saving ends setup, and the wizard then opens the last screen. */
export function ChoicesScreen({ onBack }: { onBack: () => void }) {
  const t = useT();
  const form = useSettingsForm({ keys: KEYS });
  const markers = useMarkerSourceDraft(form);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<{ message: string; stale: boolean } | null>(null);
  const [showRelay, setShowRelay] = useState(false);

  const sources = markerSources(form.getValue(MARKER_MODE_KEY));
  // Nothing is shared until this screen is saved. An unanswered choice shows
  // as on, and saving records it (silo-server#3095).
  const share = form.getValue(SHARE_KEY) !== "false";
  // Either platform still on means push is on; both are written together, and
  // only when the switch is used, so a saved difference between them stays.
  const push = PUSH_KEYS.some((key) => form.getValue(key) === "true");
  const nameEnv = form.envVar(NAME_KEY);

  /** Online lookups alone; whether this server detects its own stays as it is. */
  function setOnlineLookups(on: boolean) {
    if (sources.local) markers.setMarkerMode(on ? "both" : "local");
    else markers.setMarkerMode(on ? "online" : "off");
  }

  function setPush(on: boolean) {
    const saved = PUSH_KEYS.some((key) => form.getPersistedValue(key) === "true");
    for (const key of PUSH_KEYS) {
      if (on === saved) form.resetValue(key);
      else form.setValue(key, String(on));
    }
  }

  async function finish() {
    setBusy(true);
    setError(null);
    try {
      // One request, so setup never ends without the choices, or keeps the
      // choices without ending. Online marker lookups wait for setup.completed.
      const saved = await form.apply({
        ...Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)])),
        [SHARE_KEY]: String(share),
        "setup.completed": "true",
      });
      // The wizard moves on when the settings it reads again say so. If that
      // read failed, setup is over all the same: offer the read, not the save.
      if (!saved.settingsSnapshot) {
        setBusy(false);
        setError({ message: t("web.setup.choices.loadFailed"), stale: true });
      }
    } catch (err) {
      setBusy(false);
      setError({
        message: v2ErrorText(err, t("web.setup.choices.saveFailed")),
        // Another admin, or another tab, saved settings since these loaded.
        stale: err instanceof V2ProblemError && (err.status === 412 || err.status === 409),
      });
    }
  }

  if (form.loadError) {
    return (
      <SetupProblem
        step="choices"
        title={t("web.setup.choices.loadFailed")}
        onRetry={() => void form.retryLoad()}
      />
    );
  }

  const on = [sources.online, share, push].filter(Boolean).length;
  const name = form.getValue(NAME_KEY).trim() || DEFAULT_NAME;

  return (
    <SetupPage step="choices" words={form.isPending ? [] : [name]} progress={on / 3}>
      <SetupHeading title={t("web.setup.choices.title")} lede={t("web.setup.choices.lede")} />
      {form.isPending ? (
        <div role="status" aria-label={t("common.loading")} className="space-y-4">
          <Skeleton className="h-16 w-full rounded-xl" />
          <Skeleton className="h-24 w-full rounded-xl" />
          <Skeleton className="h-24 w-full rounded-xl" />
        </div>
      ) : (
        <SetupForm
          busy={busy}
          onSubmit={() => void finish()}
          actions={
            <>
              <Button type="submit" size="lg" disabled={busy}>
                {busy ? t("web.setup.wizard.saving") : t("web.setup.choices.finish")}
              </Button>
              <Button type="button" size="lg" variant="ghost" onClick={onBack} disabled={busy}>
                {t("common.back")}
              </Button>
            </>
          }
        >
          <div className="setup-field">
            <Label htmlFor="setup-server-name">{t("web.setup.server.nameLabel")}</Label>
            <Input
              id="setup-server-name"
              dir="auto"
              value={form.getValue(NAME_KEY)}
              placeholder={DEFAULT_NAME}
              disabled={nameEnv !== undefined}
              aria-describedby="setup-server-name-hint"
              onChange={(event) => form.setValue(NAME_KEY, event.target.value)}
            />
            <p id="setup-server-name-hint" className="text-muted-foreground text-xs">
              {nameEnv
                ? t("web.admin.settings.fields.managedByEnv", { env: nameEnv })
                : t("web.setup.server.nameDescription")}
            </p>
          </div>

          <ul className="setup-list">
            <Choice
              id="setup-online"
              label={t("web.setup.choices.onlineLabel")}
              checked={sources.online}
              onChange={setOnlineLookups}
            >
              <p>{t("web.setup.choices.onlineDescription")}</p>
            </Choice>
            <Choice
              id="setup-share"
              label={t("web.setup.choices.shareLabel")}
              checked={share}
              onChange={(on) => form.setValue(SHARE_KEY, String(on))}
            >
              <p>{t(MARKER_SHARING_DISCLOSURE_KEY)}</p>
              <p>{t("web.setup.choices.shareWhen")}</p>
            </Choice>
            <Choice
              id="setup-push"
              label={t("web.setup.choices.pushLabel")}
              checked={push}
              onChange={setPush}
            >
              <p>{t("web.setup.choices.pushDescription")}</p>
              <button
                type="button"
                className="text-foreground justify-self-start underline underline-offset-2"
                aria-expanded={showRelay}
                onClick={() => setShowRelay((shown) => !shown)}
              >
                {showRelay
                  ? t("web.setup.features.pushDisclosureHide")
                  : t("web.setup.features.pushDisclosureShow")}
              </button>
              {showRelay ? <MobilePushPrivacyDisclosure /> : null}
            </Choice>
          </ul>

          {error ? (
            <div className="setup-notice" data-tone="warn" role="alert">
              <p>{error.message}</p>
              {error.stale ? (
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className={SETTINGS_BUTTON}
                  onClick={() => {
                    form.discard();
                    setError(null);
                    void form.retryLoad();
                  }}
                >
                  {t("web.setup.choices.reload")}
                </Button>
              ) : null}
            </div>
          ) : null}
        </SetupForm>
      )}
    </SetupPage>
  );
}

function Choice({
  id,
  label,
  checked,
  onChange,
  children,
}: {
  id: string;
  label: string;
  checked: boolean;
  onChange: (on: boolean) => void;
  children: ReactNode;
}) {
  return (
    <li className="setup-choice">
      <div className="min-w-0 flex-1">
        <Label htmlFor={id} className="text-base">
          {label}
        </Label>
        <div id={`${id}-about`} className="setup-choice-about">
          {children}
        </div>
      </div>
      <Switch
        id={id}
        checked={checked}
        aria-describedby={`${id}-about`}
        onCheckedChange={onChange}
      />
    </li>
  );
}
