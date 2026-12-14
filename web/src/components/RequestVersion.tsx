import { useId, type KeyboardEvent } from "react";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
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
  asTerm,
}: {
  compact?: boolean;
  asTerm?: boolean;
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
  const title = text("web.requests.versions.requested", undefined, "Requested version");
  const value = <span className="font-medium">{label(request.requested_version)}</span>;
  if (asTerm)
    return (
      <>
        <dt className="text-muted-foreground">{title}</dt>
        <dd className="min-w-0 space-y-1 wrap-anywhere">
          {value}
          <IncludedVersions versions={request.included_versions} />
        </dd>
      </>
    );
  return (
    <div className="space-y-1 text-sm">
      <div className="flex flex-wrap justify-between gap-2">
        <span className="text-muted-foreground">{title}</span>
        {value}
      </div>
      <IncludedVersions versions={request.included_versions} />
    </div>
  );
}

// Radix defers focus and selects only while an arrow key is held. A quick tap
// or a jump to either end could leave a different version selected.
function moveVersion(event: KeyboardEvent<HTMLDivElement>) {
  const { key, currentTarget, target } = event;
  if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
  if (!(target instanceof HTMLButtonElement)) return;
  const first = key === "Home" || key === "PageUp";
  const last = key === "End" || key === "PageDown";
  if (!first && !last && !["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown"].includes(key)) return;
  const cards = Array.from(
    currentTarget.querySelectorAll<HTMLButtonElement>('[role="radio"]:enabled'),
  );
  const index = cards.indexOf(target);
  if (index < 0) return;
  // Own this key press before the roving focus and document handlers see it.
  event.preventDefault();
  event.stopPropagation();
  const rtl = getComputedStyle(currentTarget).direction === "rtl";
  const forward = key === "ArrowDown" || key === (rtl ? "ArrowLeft" : "ArrowRight");
  const next = first
    ? cards[0]
    : last
      ? cards.at(-1)
      : cards[(index + (forward ? 1 : -1) + cards.length) % cards.length];
  next?.focus();
  next?.click();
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
  const groupId = useId();
  const label = useVersionLabel();
  const text = useServerText();
  if (!versions.length)
    return (
      <p role="alert" className="text-warning-label text-sm">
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
      <legend id={groupId} className="mb-2 font-medium">
        {text("web.requests.versions.choose", undefined, "Choose a version")}
      </legend>
      {stale && !selected ? (
        <p role="alert" className="text-warning-label">
          {text(
            "web.requests.versions.changed",
            undefined,
            "The available versions or settings changed. Choose again to continue.",
          )}
        </p>
      ) : null}
      <RadioGroup
        aria-labelledby={groupId}
        value={selected?.version ?? ""}
        onValueChange={onVersion}
        onKeyDownCapture={moveVersion}
        disabled={disabled}
        className="gap-2"
      >
        {versions.map(({ version }) => {
          const hint =
            version === "both"
              ? text("web.requests.versions.copies", undefined, "Two separate copies")
              : version === "uhd"
                ? text("web.requests.versions.ultra", undefined, "One Ultra HD copy")
                : text(
                    "web.requests.versions.profile",
                    undefined,
                    "Use the server’s standard profile",
                  );
          const title = label(version);
          return (
            <RadioCardItem
              key={version}
              value={version}
              label={title}
              aria-label={title}
              aria-description={hint}
              hint={hint}
              compact
            />
          );
        })}
      </RadioGroup>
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
