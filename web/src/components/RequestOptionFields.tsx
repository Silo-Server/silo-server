import { RequestVersionPicker } from "./RequestVersion";
import { useId } from "react";
import { LockKeyhole } from "lucide-react";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import type { RequestOption, RequestOptionChoice, RequestCopyProfile } from "@/api/types";
import { useServerText } from "@/i18n";
import type { useRequestPicks } from "@/hooks/useRequestOptionPrompt";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";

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
  const text = useServerText();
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
          {option.label}
          {!grouped && option.destination ? (
            <span className="text-muted-foreground mt-0.5 block text-xs font-normal">
              {option.destination}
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
              <SelectValue
                placeholder={text("web.requests.options.choose", undefined, "Choose an option")}
              />
            </SelectTrigger>
            <SelectContent>
              {option.choices.map((choice) => (
                <SelectItem key={choice.value} value={choice.value}>
                  {choice.label}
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
          {text(
            "web.requests.versions.unavailable",
            undefined,
            "The usual request is unavailable. Choose a version to continue.",
          )}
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
        <p role="alert" className="text-sm text-amber-600 dark:text-amber-400">
          {offer?.options.length
            ? text(
                "web.requests.options.changed",
                undefined,
                "The available settings changed. Choose again before continuing.",
              )
            : text(
                "web.requests.options.removed",
                undefined,
                "These settings are no longer available. Close this dialog and review the request again.",
              )}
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
  const text = useServerText();
  return (
    <div className="space-y-0.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-muted-foreground text-xs">
          {text("web.requests.options.qualityProfile", undefined, "Quality profile")}
        </span>
        <span className="flex min-w-0 items-center gap-1.5 text-sm wrap-anywhere">
          <LockKeyhole className="text-muted-foreground size-3.5 shrink-0" aria-hidden />
          {profile.label || text("web.requests.options.serverDefault", undefined, "Server default")}
        </span>
      </div>
      <p className="text-muted-foreground text-end text-xs">
        {profile.selected_by === "requester"
          ? text("web.requests.options.selectedByRequester", undefined, "Chosen by the requester")
          : text("web.requests.options.setByAdmin", undefined, "Set by your administrator")}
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
  const text = useServerText();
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
            {choice.label}
            <span className="block text-xs">
              {[
                choice.version ? versionLabel(choice.version) : choice.destination,
                choice.by_admin
                  ? text("web.requests.options.approver", undefined, "Approver")
                  : text("web.requests.options.requester", undefined, "Requester"),
              ]
                .filter(Boolean)
                .join(" · ")}
            </span>
          </dt>
          <dd className="font-medium">{choice.value_label}</dd>
        </div>
      ))}
    </dl>
  );
}
