import { Check } from "lucide-react";
import { useId, useState, type ReactNode } from "react";

import type { AdminBackupDestination } from "@/api/v2/adminBackups";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminBackupCapabilities, useAdminBackups } from "@/hooks/queries/admin/backups";
import { useAdminSensitiveStatus, useAdminServerSettings } from "@/hooks/queries/admin/settings";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT, type MessageKey } from "@/i18n";
import { ConfirmKeyDialog, S3SetupDialog } from "@/pages/admin-backups/BackupS3Dialogs";
import {
  defaultBackupLocation,
  type BackupLocation,
} from "@/pages/admin-backups/backupPresentation";
import { BACKUP_S3_KEYS, s3FieldsFromSettings } from "@/pages/admin-backups/s3SetupModel";
import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";

import { Choice } from "./Choice";
import { LtrPath } from "./LtrPath";
import { BACKUP_DESTINATION_KEY, BACKUP_ENABLED_KEY } from "./questionKeys";
import { SetupForm, SetupHeading, SetupNews, SetupPage, SetupProblem } from "./SetupFrame";

const DEFAULT_LOCATION_COPY: Record<
  BackupLocation,
  { label: MessageKey; description: MessageKey }
> = {
  none: {
    label: "web.admin.backups.location.nowhere",
    description: "web.admin.backups.location.noneDescription",
  },
  bucket: {
    label: "web.admin.backups.location.bucket",
    description: "web.admin.backups.location.bucketDescription",
  },
  local: {
    label: "web.admin.backups.location.onThisServer",
    description: "web.admin.backups.location.localDescription",
  },
};

function asDestination(value: string): AdminBackupDestination {
  return value === "s3" ? "s3" : "default";
}

function DestinationRow({
  value,
  label,
  description,
  extra,
  disabled,
  action,
}: {
  value: AdminBackupDestination;
  label: string;
  description: string;
  extra?: ReactNode;
  disabled?: boolean;
  action?: ReactNode;
}) {
  const id = useId();
  const descriptionId = useId();
  return (
    <li className="setup-destination">
      <RadioGroupItem
        id={id}
        value={value}
        disabled={disabled}
        aria-describedby={descriptionId}
        className="mt-0.5"
      />
      <div className="min-w-0 flex-1">
        <Label htmlFor={id} className="text-base font-semibold">
          {label}
        </Label>
        <div id={descriptionId} className="setup-choice-about">
          <p>{description}</p>
          {extra}
        </div>
      </div>
      {action ? <div className="shrink-0">{action}</div> : null}
    </li>
  );
}

/**
 * Whether nightly and pre-upgrade backups run, where they are written, and
 * confirming SECRET_KEY whenever backups are encrypted in S3.
 */
export function BackupsScreen({
  form,
  onBack,
  onDone,
}: {
  form: ReturnType<typeof useSettingsForm>;
  onBack: () => void;
  onDone: () => void;
}) {
  const t = useT();
  const capabilities = useAdminBackupCapabilities();
  const backups = useAdminBackups();
  const serverSettings = useAdminServerSettings().data;
  const { data: sensitive } = useAdminSensitiveStatus();
  const [settingUpS3, setSettingUpS3] = useState(false);
  const [confirmingKey, setConfirmingKey] = useState(false);

  if (form.loadError) {
    return (
      <SetupProblem
        step="backups"
        title={t("web.setup.backups.loadFailed")}
        onRetry={() => void form.retryLoad()}
      />
    );
  }

  const loading = form.isPending || (capabilities.isPending && !capabilities.data);
  const list = backups.data;
  const enabled = form.getValue(BACKUP_ENABLED_KEY) !== "false";
  const enabledEnv = form.envVar(BACKUP_ENABLED_KEY);
  const destinationEnv = form.envVar(BACKUP_DESTINATION_KEY);
  const destinations = capabilities.data?.destinations;
  const s3Offered = destinations?.includes("s3") ?? false;
  const savedDestination =
    list?.destination ?? asDestination(form.getPersistedValue(BACKUP_DESTINATION_KEY));
  // S3SetupDialog writes backup.destination directly, so unstaged values read
  // the server's saved destination rather than a stale copy in the form.
  const draftDestination = form.isDirty(BACKUP_DESTINATION_KEY)
    ? asDestination(form.getValue(BACKUP_DESTINATION_KEY))
    : savedDestination;

  const location = defaultBackupLocation({
    hasDefault: destinations ? destinations.includes("default") : true,
    destination: list?.destination,
    items: list?.items ?? [],
    privateBucket: serverSettings?.["s3.private_bucket"] ?? "",
  });

  const s3Endpoint = (serverSettings?.[BACKUP_S3_KEYS.endpoint] ?? "").trim();
  const s3Bucket = (serverSettings?.[BACKUP_S3_KEYS.bucket] ?? "").trim();
  const s3Prefix = (serverSettings?.[BACKUP_S3_KEYS.keyPrefix] ?? "")
    .trim()
    .replace(/^\/+|\/+$/g, "");
  const s3Configured = Boolean(s3Endpoint && s3Bucket);
  const s3BucketLabel = s3Prefix ? `${s3Bucket}/${s3Prefix}` : s3Bucket;

  const encryptedDestination =
    draftDestination === "s3" || (draftDestination === "default" && location === "bucket");
  const canConfirmKey = Boolean(list?.key_check);
  const needsKey = Boolean(
    enabled && encryptedDestination && list && !list.key_confirmed && canConfirmKey,
  );
  const keyConfirmed = Boolean(enabled && encryptedDestination && list?.key_confirmed);
  const sqliteWarning = list?.warnings.find((warning) => warning.code === "sqlite_user_store");
  const statusFailed =
    (backups.isError && !backups.data) || (capabilities.isError && !capabilities.data);
  const showDestination = enabled || form.isDirty(BACKUP_DESTINATION_KEY);

  function chooseDestination(next: string) {
    if (destinationEnv !== undefined) return;
    if (next === "s3" && savedDestination !== "s3") {
      if (canConfirmKey) setSettingUpS3(true);
      return;
    }
    const target: AdminBackupDestination = next === "s3" ? "s3" : "default";
    if (target === savedDestination) form.resetValue(BACKUP_DESTINATION_KEY);
    else form.setValue(BACKUP_DESTINATION_KEY, target);
  }

  const ownCopy = DEFAULT_LOCATION_COPY[location];

  return (
    <SetupPage
      step="backups"
      words={enabled ? [t("web.setup.progress.backups")] : []}
      progress={enabled ? (needsKey ? 0.5 : 1) : 0}
    >
      <SetupHeading title={t("web.setup.backups.title")} lede={t("web.setup.backups.lede")} />
      {loading ? (
        <div role="status" aria-label={t("common.loading")} className="space-y-4">
          <Skeleton className="h-24 w-full rounded-xl" />
          <Skeleton className="h-28 w-full rounded-xl" />
        </div>
      ) : (
        <SetupForm
          busy={false}
          onSubmit={onDone}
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
          {sqliteWarning ? <SetupNews tone="warn" body={sqliteWarning.message} /> : null}
          {statusFailed ? (
            <SetupNews tone="warn" body={t("web.setup.backups.loadFailed")}>
              <Button
                type="button"
                size="sm"
                variant="outline"
                className={SETTINGS_BUTTON}
                onClick={() => {
                  void capabilities.refetch();
                  void backups.refetch();
                }}
              >
                {t("common.tryAgain")}
              </Button>
            </SetupNews>
          ) : null}

          <ul className="setup-list">
            <Choice
              id="setup-backups-enabled"
              label={t("web.admin.backups.schedule.enabled")}
              checked={enabled}
              disabled={enabledEnv !== undefined}
              onChange={(on) => form.setValue(BACKUP_ENABLED_KEY, String(on))}
            >
              <p>
                {enabledEnv
                  ? t("web.admin.settings.fields.managedByEnv", { env: enabledEnv })
                  : t("web.setup.backups.enabledDescription")}
              </p>
            </Choice>
          </ul>

          {showDestination ? (
            <section aria-labelledby="setup-backups-where">
              <h2 id="setup-backups-where" className="setup-subheading">
                {t("web.admin.backups.location.group")}
              </h2>
              {destinationEnv ? (
                <p className="setup-note mb-3">
                  {t("web.admin.settings.fields.managedByEnv", { env: destinationEnv })}
                </p>
              ) : null}
              {s3Offered ? (
                <RadioGroup
                  value={draftDestination}
                  onValueChange={chooseDestination}
                  aria-labelledby="setup-backups-where"
                  className="gap-0"
                >
                  <ul className="setup-list">
                    <DestinationRow
                      value="default"
                      label={t(ownCopy.label)}
                      description={t(ownCopy.description)}
                      disabled={location === "none" || destinationEnv !== undefined}
                    />
                    <DestinationRow
                      value="s3"
                      label={t("web.admin.backups.location.s3")}
                      description={t("web.admin.backups.location.s3Description")}
                      extra={
                        s3Configured ? (
                          <p className="text-foreground text-sm">
                            {t("web.setup.backups.s3Summary", {
                              bucket: <LtrPath path={s3BucketLabel} />,
                            })}
                          </p>
                        ) : null
                      }
                      disabled={
                        destinationEnv !== undefined ||
                        (savedDestination !== "s3" && !canConfirmKey)
                      }
                      action={
                        canConfirmKey && destinationEnv === undefined ? (
                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            className={SETTINGS_BUTTON}
                            onClick={() => setSettingUpS3(true)}
                          >
                            {t(
                              s3Configured
                                ? "web.admin.backups.location.change"
                                : "web.admin.backups.location.setUp",
                            )}
                          </Button>
                        ) : null
                      }
                    />
                  </ul>
                </RadioGroup>
              ) : (
                <div className="setup-notice" role="status">
                  <h2>{t(ownCopy.label)}</h2>
                  <p>{t(ownCopy.description)}</p>
                </div>
              )}
            </section>
          ) : null}

          {needsKey ? (
            <div className="setup-notice" data-tone="warn" role="status">
              <p>{t("web.admin.backups.warning.keyNotConfirmed")}</p>
              <Button
                type="button"
                size="sm"
                variant="outline"
                className={SETTINGS_BUTTON}
                onClick={() => setConfirmingKey(true)}
              >
                {t("web.admin.backups.confirmKey.button")}
              </Button>
            </div>
          ) : keyConfirmed ? (
            <p className="setup-watch-line setup-note" data-tone="good" role="status">
              <Check className="size-4" aria-hidden="true" />
              {t("web.admin.backups.key.confirmed")}
            </p>
          ) : null}
        </SetupForm>
      )}

      {/* Outside SetupForm so buttons in these dialogs never submit the step. */}
      {list && s3Offered && list.key_check ? (
        <S3SetupDialog
          open={settingUpS3}
          onOpenChange={setSettingUpS3}
          onSaved={() => form.resetValue(BACKUP_DESTINATION_KEY)}
          initial={s3FieldsFromSettings((key) => serverSettings?.[key] ?? "")}
          secretConfigured={sensitive?.configured.includes(BACKUP_S3_KEYS.secretKey) ?? false}
          keyCheck={list.key_check}
        />
      ) : null}
      {list && list.key_check ? (
        <ConfirmKeyDialog
          open={confirmingKey}
          onOpenChange={setConfirmingKey}
          keyCheck={list.key_check}
        />
      ) : null}
    </SetupPage>
  );
}
