import type { RequestTarget } from "@/api/types";
import { useT, useServerText } from "@/i18n";
import { TargetStatusBadge, TargetVersion, TargetWarning } from "./queueParts";
import { targetServerName } from "./requestQueueModel";

const SEPARATOR = " · ";

export function VersionSummary({ targets }: { targets: RequestTarget[] }) {
  const t = useT();
  const copies = targets.map((target) => {
    const name = target.variant || target.quality || t("web.admin.requests.detail.section.request");
    const label =
      target.quality && target.quality !== name ? [name, target.quality].join(" ") : name;
    return { label, server: targetServerName(target) };
  });
  const seen = new Set<string>();
  const duplicates = new Set<string>();
  for (const { label } of copies) {
    if (seen.has(label)) duplicates.add(label);
    seen.add(label);
  }
  return (
    <p className="text-muted-foreground line-clamp-2 text-xs wrap-anywhere">
      {copies
        .map(({ label, server }) =>
          duplicates.has(label) ? [label, server].join(SEPARATOR) : label,
        )
        .join(SEPARATOR)}
    </p>
  );
}

const columns =
  "grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 px-1 py-3 sm:grid-cols-[minmax(0,1.3fr)_minmax(0,1fr)_minmax(0,1fr)]";

export function RequestCopies({
  targets,
  singleAvailable,
}: {
  targets: RequestTarget[];
  singleAvailable: boolean;
}) {
  const t = useT();
  const text = useServerText();
  const firstRoute = targets[0]?.route_name;
  const sharedRoute =
    firstRoute && targets.every((target) => target.route_name === firstRoute)
      ? firstRoute
      : undefined;
  return (
    <div className="mx-3 pb-1 text-xs sm:mx-4">
      <div
        className={`${columns} border-border text-muted-foreground hidden border-t font-medium sm:grid`}
        aria-hidden="true"
      >
        <span>
          {text("web.admin.requests.queue.requestedVersion", undefined, "Requested version")}
        </span>
        <span>{t("web.admin.requests.detail.column.server")}</span>
        <span className="text-end">{t("web.admin.requests.detail.column.status")}</span>
      </div>
      <ul>
        {targets.map((target) => (
          <li key={target.id} className={`${columns} border-border border-t wrap-anywhere`}>
            <div className="flex flex-wrap items-baseline gap-1">
              <TargetVersion target={target} />
              {target.optional ? (
                <span className="text-muted-foreground">
                  {text("web.admin.requests.queue.optional", undefined, "Optional")}
                </span>
              ) : null}
            </div>
            <div className="text-muted-foreground col-start-1 row-start-2 sm:col-auto sm:row-auto">
              {targetServerName(target)}
              {!sharedRoute && target.route_name ? (
                <div>{t("web.admin.requests.queue.byRoute", { route: target.route_name })}</div>
              ) : null}
            </div>
            <div className="col-start-2 row-span-2 row-start-1 text-end sm:col-auto sm:row-auto">
              <TargetStatusBadge target={target} singleAvailable={singleAvailable} />
            </div>
            {target.dispatch === "uncertain" ? (
              <TargetWarning target={target} />
            ) : target.last_error ? (
              <p className="text-destructive col-span-full line-clamp-2">{target.last_error}</p>
            ) : null}
          </li>
        ))}
      </ul>
      {sharedRoute ? (
        <div className="border-border text-muted-foreground border-t px-1 py-2">
          {text("web.admin.requests.queue.routingRule", undefined, "Routing rule")}
          {SEPARATOR}
          <span className="text-foreground">{sharedRoute}</span>
        </div>
      ) : null}
    </div>
  );
}
