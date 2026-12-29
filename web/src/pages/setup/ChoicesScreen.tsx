import { useState } from "react";

import { MobilePushPrivacyDisclosure } from "@/components/notifications/MobilePushPrivacyDisclosure";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";

import { Choice } from "./Choice";
import {
  ADDRESS_KEY,
  JELLYFIN_KEY,
  JELLYFIN_WEB_KEY,
  LOCAL_ADDRESS_KEY,
  NAME_KEY,
  PUSH_KEYS,
} from "./questionKeys";
import { SetupForm, SetupHeading, SetupPage, SetupProblem } from "./SetupFrame";
import {
  currentLocation,
  isOriginAddress,
  isWebAddress,
  localOrigin,
  publicOrigin,
  withScheme,
} from "./webAddress";

const DEFAULT_NAME = "Silo";
const ADDRESS_EXAMPLE = "https://silo.example.com";
const LOCAL_ADDRESS_EXAMPLE = "http://192.168.1.20:8080";

/**
 * How the server presents itself and whom it talks to. The answers stay staged
 * in `form`, and are saved when the last step ends setup.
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
  const [showRelay, setShowRelay] = useState(false);
  const [addressError, setAddressError] = useState<string>();
  const [localAddressError, setLocalAddressError] = useState<string>();

  const jellyfin = form.getValue(JELLYFIN_KEY) === "true";
  const nameEnv = form.envVar(NAME_KEY);
  const addressEnv = form.envVar(ADDRESS_KEY);
  const localAddressEnv = form.envVar(LOCAL_ADDRESS_KEY);
  const pushEnv = PUSH_KEYS.some((key) => form.envVar(key));
  const savedPush = PUSH_KEYS.some((key) => form.getPersistedValue(key) === "true");
  const push = PUSH_KEYS.some((key) => form.getValue(key) === "true");
  const address = form.getValue(ADDRESS_KEY);
  const localAddress = form.getValue(LOCAL_ADDRESS_KEY);
  const page = currentLocation();
  const thisAddress = publicOrigin(page);
  const thisLocalAddress = localOrigin(page);

  /** Jellyfin's web app is served by the same listener, so it goes with it. */
  function setJellyfin(on: boolean) {
    form.setValue(JELLYFIN_KEY, String(on));
    if (on) form.resetValue(JELLYFIN_WEB_KEY);
    else form.setValue(JELLYFIN_WEB_KEY, "false");
  }

  /** Both platforms together, but a saved difference between them stays. */
  function setPush(on: boolean) {
    for (const key of PUSH_KEYS) {
      if (on === savedPush) form.resetValue(key);
      else form.setValue(key, String(on));
    }
  }

  function setAddress(value: string) {
    form.setValue(ADDRESS_KEY, value);
    setAddressError(undefined);
  }

  function setLocalAddress(value: string) {
    form.setValue(LOCAL_ADDRESS_KEY, value);
    setLocalAddressError(undefined);
  }

  function next() {
    const full = withScheme(address);
    if (full !== address) form.setValue(ADDRESS_KEY, full);
    const badPublic = full !== "" && !addressEnv && !isWebAddress(full);

    const fullLocal = withScheme(localAddress, "http");
    if (fullLocal !== localAddress) form.setValue(LOCAL_ADDRESS_KEY, fullLocal);
    const badLocal = fullLocal !== "" && !localAddressEnv && !isOriginAddress(fullLocal);

    if (badPublic) setAddressError(t("web.setup.choices.addressInvalid"));
    if (badLocal) setLocalAddressError(t("web.setup.choices.localAddressInvalid"));
    if (badPublic) {
      document.getElementById("setup-address")?.focus();
      return;
    }
    if (badLocal) {
      document.getElementById("setup-local-address")?.focus();
      return;
    }
    onDone();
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

  const on = [address !== "", localAddress !== "", jellyfin, push].filter(Boolean).length;
  const name = form.getValue(NAME_KEY).trim() || DEFAULT_NAME;

  return (
    <SetupPage step="choices" words={form.isPending ? [] : [name]} progress={on / 4}>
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
              aria-invalid={addressError ? true : undefined}
              aria-describedby="setup-address-hint"
              onChange={(event) => setAddress(event.target.value)}
            />
            <p
              id="setup-address-hint"
              role={addressError ? "alert" : undefined}
              className={
                addressError ? "text-destructive text-xs" : "text-muted-foreground text-xs"
              }
            >
              {addressError ??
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

          <div className="setup-field">
            <Label htmlFor="setup-local-address">
              {t("web.admin.settings.general.network.localUrl.label")}
            </Label>
            <Input
              id="setup-local-address"
              type="url"
              dir="ltr"
              autoCapitalize="none"
              spellCheck={false}
              value={localAddress}
              placeholder={LOCAL_ADDRESS_EXAMPLE}
              disabled={localAddressEnv !== undefined}
              aria-invalid={localAddressError ? true : undefined}
              aria-describedby="setup-local-address-hint"
              onChange={(event) => setLocalAddress(event.target.value)}
            />
            <p
              id="setup-local-address-hint"
              role={localAddressError ? "alert" : undefined}
              className={
                localAddressError ? "text-destructive text-xs" : "text-muted-foreground text-xs"
              }
            >
              {localAddressError ??
                (localAddressEnv
                  ? t("web.admin.settings.fields.managedByEnv", { env: localAddressEnv })
                  : t("web.admin.settings.general.network.localUrl.description"))}
            </p>
            {thisLocalAddress && localAddress === "" && !localAddressEnv ? (
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="justify-self-start"
                onClick={() => setLocalAddress(thisLocalAddress)}
              >
                {t("web.setup.choices.addressUse", { address: thisLocalAddress })}
              </Button>
            ) : null}
          </div>

          <ul className="setup-list">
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
              <Choice
                id="setup-push"
                label={t("web.setup.choices.pushTitle")}
                checked={push}
                onChange={setPush}
                footer={
                  <div className="setup-watch grid gap-2">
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
                }
              >
                <p className="italic">{t("web.setup.choices.pushDescription")}</p>
              </Choice>
            )}
          </ul>
        </SetupForm>
      )}
    </SetupPage>
  );
}
