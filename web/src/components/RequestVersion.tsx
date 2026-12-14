import { useId, type KeyboardEvent } from "react";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import type { RequestOptionOffer, RequestVersionOffer } from "@/api/types";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

function IncludedVersions({ versions }: { versions?: string[] }) {
  const t = useT();
  const label = useVersionLabel();
  if (!versions?.length) return null;
  const names = versions.map(label).join(" + ");
  return (
    <p className="text-muted-foreground text-xs">
      {t("web.requests.versions.included", { names })}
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
  const t = useT();
  const label = useVersionLabel();
  if (!request.requested_version) return null;
  if (compact)
    return (
      <div className="text-muted-foreground text-xs wrap-anywhere">
        {label(request.requested_version)}
        <IncludedVersions versions={request.included_versions} />
      </div>
    );
  const title = t("web.requests.versions.requested");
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
  const t = useT();
  if (!versions.length)
    return (
      <p role="alert" className="text-warning-label text-sm">
        {t("web.requests.versions.removed")}
      </p>
    );
  return (
    <fieldset
      disabled={disabled}
      className="mb-3 min-w-0 space-y-2 text-sm group-data-[side=top]/versions:order-last group-data-[side=top]/versions:mb-0 group-data-[side=top]/versions:not-only:mt-3 last:mb-0"
    >
      <legend id={groupId} className="mb-2 font-medium">
        {t("web.requests.versions.choose")}
      </legend>
      {stale && !selected ? (
        <p role="alert" className="text-warning-label">
          {t("web.requests.versions.changed")}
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
              ? t("web.requests.versions.copies")
              : version === "uhd"
                ? t("web.requests.versions.ultra")
                : t("web.requests.versions.profile");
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
                ? t("web.requests.versions.approveBoth")
                : t("web.requests.versions.approval")
              : t("web.requests.versions.automatic")}
          </p>
        ) : null}
      </div>
    </fieldset>
  );
}
