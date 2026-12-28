import { useState, type ReactNode } from "react";

import { MobilePushPrivacyDisclosure } from "@/components/notifications/MobilePushPrivacyDisclosure";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import {
  MARKER_MODE_KEY,
  markerSources,
  useMarkerSourceDraft,
} from "@/pages/admin-settings/useMarkerSourceDraft";

import { ADDRESS_KEY, JELLYFIN_KEY, JELLYFIN_WEB_KEY, NAME_KEY, PUSH_KEYS } from "./questionKeys";
import { SetupForm, SetupHeading, SetupPage, SetupProblem } from "./SetupFrame";
import { isWebAddress, publicOrigin, withScheme } from "./webAddress";

const DEFAULT_NAME = "Silo";
const ADDRESS_EXAMPLE = "https://silo.example.com";

/**
 * How the server presents itself and whom it talks to. The answers stay staged
 * in `form`, and are saved when the next step ends setup.
 */
export function ChoicesScreen({
  form,
  onBack,
  onDone,
}: {
  form: ReturnType<typeof useSettingsForm>;
  onBack: () => void;
  onDone: () => void;
}) {
  const t = useT();
  const markers = useMarkerSourceDraft(form);
  const [showRelay, setShowRelay] = useState(false);
  const [errors, setErrors] = useState<{ address?: string; push?: string }>({});
  const [pushAnswer, setPushAnswer] = useState<boolean>();

  const sources = markerSources(form.getValue(MARKER_MODE_KEY));
  const jellyfin = form.getValue(JELLYFIN_KEY) === "true";
  const nameEnv = form.envVar(NAME_KEY);
  const addressEnv = form.envVar(ADDRESS_KEY);
  const pushEnv = PUSH_KEYS.some((key) => form.envVar(key));
  // Push is on until someone says no, so only a saved no counts as an answer.
  const savedPush = PUSH_KEYS.some((key) => form.getPersistedValue(key) === "true");
  const push = pushAnswer ?? (savedPush ? undefined : false);
  const address = form.getValue(ADDRESS_KEY);
  const thisAddress = publicOrigin(window.location);

  /** Online lookups alone; whether this server detects its own stays as it is. */
  function setOnlineLookups(on: boolean) {
    if (sources.local) markers.setMarkerMode(on ? "both" : "local");
    else markers.setMarkerMode(on ? "online" : "off");
  }

  /** Jellyfin's web app is served by the same listener, so it goes with it. */
  function setJellyfin(on: boolean) {
    form.setValue(JELLYFIN_KEY, String(on));
    if (on) form.resetValue(JELLYFIN_WEB_KEY);
    else form.setValue(JELLYFIN_WEB_KEY, "false");
  }

  /** Both platforms together, but a saved difference between them stays. */
  function answerPush(on: boolean) {
    setPushAnswer(on);
    setErrors((current) => ({ ...current, push: undefined }));
    for (const key of PUSH_KEYS) {
      if (on === savedPush) form.resetValue(key);
      else form.setValue(key, String(on));
    }
  }

  function setAddress(value: string) {
    form.setValue(ADDRESS_KEY, value);
    setErrors((current) => ({ ...current, address: undefined }));
  }

  function next() {
    const full = withScheme(address);
    if (full !== address) form.setValue(ADDRESS_KEY, full);
    const found = {
      address:
        full !== "" && !addressEnv && !isWebAddress(full)
          ? t("web.setup.choices.addressInvalid")
          : undefined,
      push: push === undefined && !pushEnv ? t("web.setup.choices.pushRequired") : undefined,
    };
    setErrors(found);
    if (!found.address && !found.push) onDone();
    else document.getElementById(found.address ? "setup-address" : "setup-push-allow")?.focus();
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

  const on = [sources.online, jellyfin, push].filter(Boolean).length;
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

          <div className="setup-field">
            <Label htmlFor="setup-address">{t("web.setup.choices.addressLabel")}</Label>
            <Input
              id="setup-address"
              type="url"
              dir="ltr"
              autoCapitalize="none"
              spellCheck={false}
              value={address}
              placeholder={ADDRESS_EXAMPLE}
              disabled={addressEnv !== undefined}
              aria-invalid={errors.address ? true : undefined}
              aria-describedby="setup-address-hint"
              onChange={(event) => setAddress(event.target.value)}
            />
            <p
              id="setup-address-hint"
              role={errors.address ? "alert" : undefined}
              className={
                errors.address ? "text-destructive text-xs" : "text-muted-foreground text-xs"
              }
            >
              {errors.address ??
                (addressEnv
                  ? t("web.admin.settings.fields.managedByEnv", { env: addressEnv })
                  : t("web.setup.choices.addressHint"))}
            </p>
            {thisAddress && address === "" && !addressEnv ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="justify-self-start"
                onClick={() => setAddress(thisAddress)}
              >
                {t("web.setup.choices.addressUse", { address: thisAddress })}
              </Button>
            ) : null}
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
              id="setup-jellyfin"
              label={t("web.admin.settings.compatibilityProxies.jellyfin.enable")}
              checked={jellyfin}
              disabled={form.envVar(JELLYFIN_KEY) !== undefined}
              onChange={setJellyfin}
            >
              <p>{t("web.setup.choices.jellyfinDescription")}</p>
            </Choice>
            {pushEnv ? null : (
              <li className="setup-question">
                <p id="setup-push-title" className="text-base font-medium">
                  {t("web.setup.choices.pushTitle")}
                </p>
                <div id="setup-push-about" className="setup-choice-about">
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
                </div>
                <div
                  role="radiogroup"
                  aria-labelledby="setup-push-title"
                  aria-describedby={
                    errors.push ? "setup-push-about setup-push-error" : "setup-push-about"
                  }
                  aria-invalid={errors.push ? true : undefined}
                  className="setup-types setup-answers"
                >
                  {[true, false].map((answer) => (
                    <label key={String(answer)} className="setup-type">
                      <input
                        id={answer ? "setup-push-allow" : undefined}
                        type="radio"
                        name="setup-push"
                        checked={push === answer}
                        onChange={() => answerPush(answer)}
                      />
                      {answer ? t("web.setup.choices.pushAllow") : t("web.setup.choices.pushDeny")}
                    </label>
                  ))}
                </div>
                {errors.push ? (
                  <p id="setup-push-error" role="alert" className="text-destructive text-xs">
                    {errors.push}
                  </p>
                ) : null}
              </li>
            )}
          </ul>
        </SetupForm>
      )}
    </SetupPage>
  );
}

/** A switch with what it does under its name. */
export function Choice({
  id,
  label,
  checked,
  disabled,
  onChange,
  children,
}: {
  id: string;
  label: string;
  checked: boolean;
  disabled?: boolean;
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
        disabled={disabled}
        aria-describedby={`${id}-about`}
        onCheckedChange={onChange}
      />
    </li>
  );
}
