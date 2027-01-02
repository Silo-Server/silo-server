import { useId, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  adminTvScope,
  captureAdminTvAuthority,
  clearAdminTvProgramImages,
  type AdminTvSettings,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { adminTvKeys, useAdminTvProgramImages } from "@/hooks/queries/admin/tv";
import { numberText, useT } from "@/i18n";
import { formatFileSize } from "@/lib/mediaFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";

import { FieldGroup } from "./FieldGroup";
import {
  MAX_PICTURES_MB,
  MIN_PICTURES_MB,
  savedPicturesMB,
  validPicturesMB,
  type PictureEdits,
} from "./pictureEdits";
import {
  SETTINGS_BUTTON,
  SETTINGS_CONTROL_WIDTH,
  SETTINGS_NUMBER_WIDTH,
  SettingFieldRow,
  SettingFieldStatus,
} from "./SettingField";

const DIR_VARIABLE = "SILO_TV_PROGRAM_IMAGE_CACHE_DIR";

/**
 * Where the pictures TV guides name for programs are saved, when, and how much
 * space they take. The page stages and saves the settings; what is saved now is
 * read, and cleared, here.
 */
export function GuidePictures({
  saved,
  edits,
  errors,
  disabled,
  onChange,
}: {
  saved: AdminTvSettings;
  edits: PictureEdits;
  /** Why the server refused a setting, by the setting's name. */
  errors: Record<string, string>;
  disabled: boolean;
  onChange: (edits: PictureEdits) => void;
}) {
  const t = useT();
  const id = useId();
  const queryClient = useQueryClient();
  const images = useAdminTvProgramImages();
  const status = images.data;
  const [confirming, setConfirming] = useState(false);
  const clearButton = useRef<HTMLButtonElement>(null);
  const { pending: clearing, run } = useSingleFlight();

  const storage = edits.program_image_storage ?? saved.program_image_storage;
  const inBucket = storage === "bucket";
  const offersBucket = status?.bucket_available || saved.program_image_storage === "bucket";
  const saving = edits.program_image_saving ?? saved.program_image_saving;
  const locked = status?.dir_locked === true;
  const limit = edits.picturesMB ?? savedPicturesMB(saved);
  const invalidLimit = edits.picturesMB !== undefined && !validPicturesMB(edits.picturesMB);
  const limitError = invalidLimit
    ? t("web.admin.tv.settings.wholeRange", {
        min: numberText(MIN_PICTURES_MB),
        max: numberText(MAX_PICTURES_MB),
      })
    : errors.program_image_max_bytes;

  const errorText = (field: string, text: string | undefined) =>
    text ? (
      <p
        id={`${id}-${field}-error`}
        role="alert"
        className="text-destructive text-xs wrap-anywhere"
      >
        {text}
      </p>
    ) : null;
  const describedBy = (field: string, text: string | undefined) =>
    `${id}-${field}-help` + (text ? ` ${id}-${field}-error` : "");

  function clear() {
    return run(async () => {
      const context = captureAdminTvAuthority();
      const queryKey = adminTvKeys.programImages(adminTvScope(context));
      try {
        const cleared = await clearAdminTvProgramImages(context);
        // A read started before the clear would bring the old numbers back.
        await queryClient.cancelQueries({ queryKey });
        queryClient.setQueryData(queryKey, cleared);
        toast.success(t("web.admin.tv.pictures.cleared"));
      } catch (err) {
        toast.error(readableErrorText(err, t("web.admin.tv.pictures.clearFailed")));
      }
      setConfirming(false);
    });
  }

  return (
    <FieldGroup
      label={t("web.admin.tv.pictures.heading")}
      description={t("web.admin.tv.pictures.headingDescription")}
      dirty={Object.keys(edits).length > 0}
    >
      <SettingFieldRow
        label={t("web.admin.tv.pictures.storage")}
        htmlFor={`${id}-storage`}
        dirty={edits.program_image_storage !== undefined}
        restartRequired
        description={t(
          status && !offersBucket
            ? "web.admin.tv.pictures.storageNoBucket"
            : "web.admin.tv.pictures.storageHelp",
        )}
        descriptionId={`${id}-storage-help`}
        status={
          errorText("storage", errors.program_image_storage) ??
          (status?.restart_required ? (
            <SettingFieldStatus tone="warn">
              {t("web.admin.tv.pictures.restartNeeded")}
            </SettingFieldStatus>
          ) : status && !status.bucket_available && saved.program_image_storage === "bucket" ? (
            <SettingFieldStatus tone="warn">
              {t("web.admin.tv.pictures.storageBucketGone")}
            </SettingFieldStatus>
          ) : null)
        }
      >
        <Select
          value={storage}
          disabled={disabled}
          onValueChange={(next) =>
            onChange({
              program_image_storage: next === "bucket" ? "bucket" : "server",
              // Back to what is saved: choosing the bucket had changed it.
              program_image_saving: undefined,
            })
          }
        >
          <SelectTrigger
            id={`${id}-storage`}
            className={SETTINGS_CONTROL_WIDTH}
            aria-invalid={Boolean(errors.program_image_storage)}
            aria-describedby={describedBy("storage", errors.program_image_storage)}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent className={TOUCH_TARGETS}>
            <SelectItem value="server">{t("web.admin.tv.pictures.storageServer")}</SelectItem>
            {offersBucket ? (
              <SelectItem value="bucket">{t("web.admin.tv.pictures.storageBucket")}</SelectItem>
            ) : null}
          </SelectContent>
        </Select>
      </SettingFieldRow>
      {inBucket ? null : (
        <SettingFieldRow
          label={t("web.admin.tv.pictures.folder")}
          htmlFor={`${id}-folder`}
          dirty={edits.program_image_dir !== undefined}
          restartRequired
          description={t("web.admin.tv.pictures.folderHelp")}
          descriptionId={`${id}-folder-help`}
          managedByEnv={locked ? DIR_VARIABLE : undefined}
          status={
            errorText("folder", errors.program_image_dir) ??
            (status?.dir_source === "temporary" ? (
              <SettingFieldStatus tone="warn">
                {t("web.admin.tv.pictures.folderTemporary")}
              </SettingFieldStatus>
            ) : null)
          }
        >
          <Input
            id={`${id}-folder`}
            dir="ltr"
            autoComplete="off"
            spellCheck={false}
            className={cn("border-muted-foreground/25", SETTINGS_CONTROL_WIDTH)}
            value={
              locked
                ? (status.dir ?? "")
                : (edits.program_image_dir ?? saved.program_image_dir ?? "")
            }
            placeholder={locked ? undefined : status?.default_dir}
            disabled={disabled || locked}
            aria-invalid={Boolean(errors.program_image_dir)}
            aria-describedby={describedBy("folder", errors.program_image_dir)}
            onChange={(event) => onChange({ program_image_dir: event.target.value })}
          />
        </SettingFieldRow>
      )}
      <SettingFieldRow
        label={t("web.admin.tv.pictures.saving")}
        htmlFor={`${id}-saving`}
        dirty={edits.program_image_saving !== undefined}
        description={t(
          inBucket ? "web.admin.tv.pictures.savingBucketHelp" : "web.admin.tv.pictures.savingHelp",
        )}
        descriptionId={`${id}-saving-help`}
        status={errorText("saving", errors.program_image_saving)}
      >
        <Select
          value={saving}
          disabled={disabled || inBucket}
          onValueChange={(next) =>
            onChange({ program_image_saving: next === "ahead" ? "ahead" : "viewed" })
          }
        >
          <SelectTrigger
            id={`${id}-saving`}
            className={SETTINGS_CONTROL_WIDTH}
            aria-invalid={Boolean(errors.program_image_saving)}
            aria-describedby={describedBy("saving", errors.program_image_saving)}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent className={TOUCH_TARGETS}>
            <SelectItem value="viewed">{t("web.admin.tv.pictures.savingViewed")}</SelectItem>
            <SelectItem value="ahead">{t("web.admin.tv.pictures.savingAhead")}</SelectItem>
          </SelectContent>
        </Select>
      </SettingFieldRow>
      <SettingFieldRow
        label={t("web.admin.tv.pictures.limit")}
        htmlFor={`${id}-limit`}
        dirty={edits.picturesMB !== undefined}
        description={t(
          inBucket ? "web.admin.tv.pictures.limitBucketHelp" : "web.admin.tv.pictures.limitHelp",
        )}
        descriptionId={`${id}-limit-help`}
        status={errorText("limit", limitError)}
        unit={t("web.admin.common.units.megabytes")}
      >
        <Input
          id={`${id}-limit`}
          type="number"
          min={MIN_PICTURES_MB}
          max={MAX_PICTURES_MB}
          step={1}
          className={cn("border-muted-foreground/25", SETTINGS_NUMBER_WIDTH)}
          value={limit}
          disabled={disabled}
          aria-invalid={Boolean(limitError)}
          aria-describedby={describedBy("limit", limitError)}
          onChange={(event) => onChange({ picturesMB: event.target.value })}
        />
      </SettingFieldRow>
      <SettingFieldRow
        label={t("web.admin.tv.pictures.used")}
        description={
          status
            ? status.running
              ? t("web.admin.tv.pictures.usedValue", {
                  size: formatFileSize(status.used_bytes, {
                    fallback: t("web.common.format.size.bytes", { size: 0 }),
                  }),
                  count: status.image_count,
                })
              : t("web.admin.tv.pictures.notRunning")
            : images.isError
              ? t("web.admin.tv.pictures.loadFailed")
              : undefined
        }
      >
        {images.isError && !status ? (
          <Button
            type="button"
            variant="outline"
            className={SETTINGS_BUTTON}
            onClick={() => void images.refetch()}
          >
            {t("common.tryAgain")}
          </Button>
        ) : (
          <Button
            ref={clearButton}
            type="button"
            variant="outline"
            className={SETTINGS_BUTTON}
            disabled={!status}
            onClick={() => setConfirming(true)}
          >
            {t("web.admin.tv.pictures.clear")}
          </Button>
        )}
      </SettingFieldRow>
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={t("web.admin.tv.pictures.clearTitle")}
        description={t("web.admin.tv.pictures.clearDescription")}
        confirmLabel={t("web.admin.tv.pictures.clear")}
        isPending={clearing}
        className={TOUCH_TARGETS}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          clearButton.current?.focus();
        }}
        onConfirm={(event) => {
          event.preventDefault();
          void clear();
        }}
      />
    </FieldGroup>
  );
}
