import { RequestVersionPicker } from "./RequestVersion";
import { useId } from "react";
import type { RequestOptionChoice } from "@/api/types";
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
  if (!offer?.options.length && !stale && !versions) return null;
  return (
    <div className="min-w-0">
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
      {offer?.options.map((option) => {
        const id = `${baseID}-${option.key}`;
        return (
          <div
            key={option.key}
            className="border-border flex flex-col gap-2 border-t py-3 last:pb-0 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
          >
            <label htmlFor={id} className="min-w-0 text-sm font-medium wrap-anywhere">
              {option.label}
              {option.destination ? (
                <span className="text-muted-foreground mt-0.5 block text-xs font-normal">
                  {option.destination}
                </span>
              ) : null}
            </label>
            <Select
              value={picks[option.key] ?? ""}
              onValueChange={(value) => onPick(option.key, value)}
              disabled={disabled}
            >
              <SelectTrigger id={id} className="w-full min-w-0 sm:w-1/2 sm:shrink-0">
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
          </div>
        );
      })}
    </div>
  );
}

export function SavedRequestOptions({ choices }: { choices?: RequestOptionChoice[] }) {
  const text = useServerText();
  if (!choices?.length) return null;
  return (
    <dl className="bg-muted/40 space-y-2 rounded-lg p-3 text-sm">
      {choices.map((choice, index) => (
        <div key={index} className="flex flex-wrap justify-between gap-x-3 gap-y-1 wrap-anywhere">
          <dt className="text-muted-foreground">
            {choice.label}
            <span className="block text-xs">
              {[
                choice.destination,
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
