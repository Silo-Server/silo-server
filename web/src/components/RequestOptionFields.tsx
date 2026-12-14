import { RequestVersionPicker } from "./RequestVersion";
import { useId } from "react";
import { LockKeyhole } from "lucide-react";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import type { RequestOption, RequestOptionChoice, RequestCopyProfile } from "@/api/types";
import { useT, type Translate } from "@/i18n";
import type { useRequestPicks } from "@/hooks/useRequestOptionPrompt";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";

// Request keys are opaque. Only the built-in captions and numbered placeholders
// have known meanings. A profile named “Folder 1” is still a profile name.
function fieldLabel(t: Translate, label: string) {
  if (label === "Quality profile") return t("web.requests.options.qualityProfile");
  if (label === "Library folder") return t("requests.plan.libraryFolder");
  return label;
}

function choiceLabel(t: Translate, field: string, value: string) {
  if (field !== "Library folder") return value;
  const index = /^Folder ([1-9]\d*)$/.exec(value)?.[1];
  return index ? t("requests.plan.folderNumber", { index }) : value;
}

function destinationLabel(t: Translate, destination?: string) {
  const index = destination && /^Destination ([1-9]\d*)$/.exec(destination)?.[1];
  return index ? t("requests.plan.destinationNumber", { index }) : destination;
}

export function RequestOptionFields({
  automaticUnavailable,
  versions,
  version,
  onVersion,
  offer,
  picks,
  onPick,
  stale,
  disabled,
}: ReturnType<typeof useRequestPicks>["fields"] & { disabled?: boolean }) {
  const baseID = useId();
  const t = useT();
  const versionLabel = useVersionLabel();
  const profiles = offer?.profiles;
  if (!offer?.options.length && !profiles?.length && !stale && !versions) return null;
  function renderOption(option: RequestOption, grouped: boolean) {
    const id = `${baseID}-${option.key}`;
    return (
      <div
        key={option.key}
        className={
          grouped
            ? "flex items-center justify-between gap-2"
            : "border-border flex flex-col gap-2 border-t py-3 last:pb-0 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
        }
      >
        <label
          htmlFor={id}
          className={
            grouped
              ? "text-muted-foreground text-xs wrap-anywhere"
              : "min-w-0 text-sm font-medium wrap-anywhere"
          }
        >
          {fieldLabel(t, option.label)}
          {!grouped && option.destination ? (
            <span className="text-muted-foreground mt-0.5 block text-xs font-normal">
              {destinationLabel(t, option.destination)}
            </span>
          ) : null}
        </label>
        {option.single_profile && option.choices.length === 1 ? (
          <output id={id} className="flex min-w-0 items-center gap-1.5 text-sm wrap-anywhere">
            <LockKeyhole className="text-muted-foreground size-3.5 shrink-0" aria-hidden />
            {option.choices[0]?.label}
          </output>
        ) : (
          <Select
            value={picks[option.key] ?? ""}
            onValueChange={(value) => onPick(option.key, value)}
            disabled={disabled}
          >
            <SelectTrigger
              id={id}
              className={
                grouped ? "w-[56%] min-w-0 shrink-0" : "w-full min-w-0 sm:w-1/2 sm:shrink-0"
              }
            >
              <SelectValue placeholder={t("web.requests.options.choose")} />
            </SelectTrigger>
            <SelectContent>
              {option.choices.map((choice) => (
                <SelectItem key={choice.value} value={choice.value}>
                  {choiceLabel(t, option.label, choice.label)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </div>
    );
  }

  return (
    <div className="min-w-0 group-data-[side=top]/versions:flex group-data-[side=top]/versions:flex-col group-data-[side=top]/versions:[&>div:first-of-type]:border-t-0 group-data-[side=top]/versions:[&>div:first-of-type]:pt-0 group-data-[side=top]/versions:[&>div:last-child]:border-b group-data-[side=top]/versions:[&>div:last-child]:pb-2">
      {automaticUnavailable && versions?.length ? (
        <p role="status" className="text-muted-foreground mb-3 text-sm">
          {t("web.requests.versions.unavailable")}
        </p>
      ) : null}
      {versions ? (
        <RequestVersionPicker
          versions={versions}
          selected={version}
          onVersion={onVersion}
          disabled={disabled}
          stale={stale}
        />
      ) : null}
      {stale && !versions ? (
        <p role="alert" className="text-warning-label text-sm">
          {offer?.options.length
            ? t("web.requests.options.changed")
            : t("web.requests.options.removed")}
        </p>
      ) : null}
      {profiles?.map((profile) => (
        <div
          key={profile.version}
          role="group"
          aria-label={versionLabel(profile.version)}
          className="space-y-1.5 border-t py-2 last:pb-0"
        >
          <div className="text-sm font-medium">{versionLabel(profile.version)}</div>
          {!profile.editable && <LockedProfile profile={profile} />}
          {offer?.options
            .filter((option) => option.version === profile.version)
            .map((option) => renderOption(option, true))}
        </div>
      ))}
      {offer?.options
        .filter((option) => !profiles?.some((profile) => profile.version === option.version))
        .map((option) => renderOption(option, false))}
    </div>
  );
}

function LockedProfile({ profile }: { profile: RequestCopyProfile }) {
  const t = useT();
  return (
    <div className="space-y-0.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-muted-foreground text-xs">
          {t("web.requests.options.qualityProfile")}
        </span>
        <span className="flex min-w-0 items-center gap-1.5 text-sm wrap-anywhere">
          <LockKeyhole className="text-muted-foreground size-3.5 shrink-0" aria-hidden />
          {profile.label || t("web.requests.options.serverDefault")}
        </span>
      </div>
      <p className="text-muted-foreground text-end text-xs">
        {profile.selected_by === "requester"
          ? t("web.requests.options.selectedByRequester")
          : t("web.requests.options.setByAdmin")}
      </p>
    </div>
  );
}

export function SavedRequestOptions({
  choices,
  profiles,
}: {
  choices?: RequestOptionChoice[];
  profiles?: RequestCopyProfile[];
}) {
  const t = useT();
  const versionLabel = useVersionLabel();
  // Keep the old selection visible when a locked default has replaced it.
  const saved = choices?.filter(
    (choice) =>
      !choice.quality_profile ||
      !profiles?.some(
        (profile) =>
          !profile.editable &&
          profile.version === choice.version &&
          profile.selected_by === (choice.by_admin ? "approver" : "requester") &&
          profile.label === choice.value_label,
      ),
  );
  if (!saved?.length) return null;
  return (
    <dl className="bg-muted/40 space-y-2 rounded-lg p-3 text-sm">
      {saved.map((choice, index) => (
        <div key={index} className="flex flex-wrap justify-between gap-x-3 gap-y-1 wrap-anywhere">
          <dt className="text-muted-foreground">
            {fieldLabel(t, choice.label)}
            <span className="block text-xs">
              {[
                choice.version
                  ? versionLabel(choice.version)
                  : destinationLabel(t, choice.destination),
                choice.by_admin
                  ? t("web.requests.options.approver")
                  : t("web.requests.options.requester"),
              ]
                .filter(Boolean)
                .join(" · ")}
            </span>
          </dt>
          <dd className="font-medium">{choiceLabel(t, choice.label, choice.value_label)}</dd>
        </div>
      ))}
    </dl>
  );
}
