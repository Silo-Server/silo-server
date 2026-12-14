import { useId } from "react";
import type { RequestOptionOffer, RequestVersionOffer } from "@/api/types";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useServerText } from "@/i18n";
import { cn } from "@/lib/utils";

function IncludedVersions({ versions }: { versions?: string[] }) {
  const text = useServerText();
  const label = useVersionLabel();
  if (!versions?.length) return null;
  const names = versions.map(label).join(" + ");
  return (
    <p className="text-muted-foreground text-xs">
      {text("web.requests.versions.included", { names }, `Also included by your server · ${names}`)}
    </p>
  );
}

export function RequestedVersion({
  request,
  compact,
}: {
  compact?: boolean;
  request: Pick<RequestOptionOffer, "requested_version" | "included_versions">;
}) {
  const text = useServerText();
  const label = useVersionLabel();
  if (!request.requested_version) return null;
  if (compact)
    return (
      <div className="text-muted-foreground text-xs wrap-anywhere">
        {label(request.requested_version)}
        <IncludedVersions versions={request.included_versions} />
      </div>
    );
  return (
    <div className="space-y-1 text-sm">
      <div className="flex flex-wrap justify-between gap-2">
        <span className="text-muted-foreground">
          {text("web.requests.versions.requested", undefined, "Requested version")}
        </span>
        <span className="font-medium">{label(request.requested_version)}</span>
      </div>
      <IncludedVersions versions={request.included_versions} />
    </div>
  );
}

export function RequestVersionPicker({
  versions,
  selected,
  onVersion,
  disabled,
  stale,
}: {
  versions: RequestVersionOffer[];
  selected?: RequestVersionOffer;
  onVersion: (value: string) => void;
  disabled?: boolean;
  stale: boolean;
}) {
  const name = useId();
  const label = useVersionLabel();
  const text = useServerText();
  if (!versions.length)
    return (
      <p role="alert" className="text-sm text-amber-600 dark:text-amber-400">
        {text(
          "web.requests.versions.removed",
          undefined,
          "Version selection is no longer available. Close this dialog and review the request again.",
        )}
      </p>
    );
  return (
    <fieldset
      disabled={disabled}
      className="mb-3 min-w-0 space-y-2 text-sm group-data-[side=top]/versions:order-last group-data-[side=top]/versions:mb-0 group-data-[side=top]/versions:not-only:mt-3 last:mb-0"
    >
      <legend className="mb-2 font-medium">
        {text("web.requests.versions.choose", undefined, "Choose a version")}
      </legend>
      {stale && !selected ? (
        <p role="alert" className="text-amber-600 dark:text-amber-400">
          {text(
            "web.requests.versions.changed",
            undefined,
            "The available versions or settings changed. Choose again to continue.",
          )}
        </p>
      ) : null}
      {versions.map((version) => (
        <label
          key={version.version}
          className={cn(
            "has-focus-visible:ring-ring flex cursor-pointer items-center gap-3 rounded-lg border px-3 py-2.5 has-focus-visible:ring-2",
            selected === version ? "bg-muted/50 border-foreground" : "hover:bg-muted/30",
          )}
        >
          <input
            type="radio"
            name={name}
            value={version.version}
            checked={selected === version}
            onChange={() => onVersion(version.version)}
            aria-label={label(version.version)}
            className="border-muted-foreground checked:border-foreground checked:before:bg-foreground grid size-4 shrink-0 cursor-pointer appearance-none place-content-center rounded-full border checked:before:size-2 checked:before:rounded-full forced-colors:appearance-auto"
          />
          <span className="min-w-0 wrap-anywhere">
            <span className="block font-medium">{label(version.version)}</span>
            <span className="text-muted-foreground block text-xs">
              {version.version === "both"
                ? text("web.requests.versions.copies", undefined, "Two separate copies")
                : version.version === "uhd"
                  ? text("web.requests.versions.ultra", undefined, "One Ultra HD copy")
                  : text(
                      "web.requests.versions.profile",
                      undefined,
                      "Use the server’s standard profile",
                    )}
            </span>
          </span>
        </label>
      ))}
      {/* Keep the choices anchored above the approval note, including any required companion. */}
      <div
        aria-live="polite"
        className={cn(
          "space-y-1",
          versions.some((version) => version.includes?.length)
            ? "group-data-[side=top]/versions:min-h-9"
            : "group-data-[side=top]/versions:min-h-4",
        )}
      >
        <IncludedVersions versions={selected?.includes} />
        {selected ? (
          <p className="text-muted-foreground text-xs">
            {selected.requires_approval
              ? selected.version === "both"
                ? text(
                    "web.requests.versions.approveBoth",
                    undefined,
                    "Both copies will wait for admin approval.",
                  )
                : text(
                    "web.requests.versions.approval",
                    undefined,
                    "This request needs admin approval.",
                  )
              : text(
                  "web.requests.versions.automatic",
                  undefined,
                  "Usually approved automatically.",
                )}
          </p>
        ) : null}
      </div>
    </fieldset>
  );
}
