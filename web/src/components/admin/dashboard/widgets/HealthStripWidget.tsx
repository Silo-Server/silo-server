import type { ComponentType, ReactNode } from "react";
import { Link } from "react-router";
import { AlertTriangle, Clock, Database, Server, Tag, Zap } from "lucide-react";

import type { AdminHealthComponent } from "@/api/types";
import { Card, CardContent } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminNodes } from "@/hooks/queries/admin/nodes";
import { useAdminServerStatus } from "@/hooks/queries/admin/settings";
import { useBuildInfo } from "@/hooks/queries/admin/system";
import { cn } from "@/lib/utils";
import { SectionError } from "../feedback";
import { formatLatency, formatUptime } from "../format";
import { formatLocale } from "@/lib/appLocale";
import { useT } from "@/i18n";

const POSTGRES = "Postgres";
const REDIS = "Redis";

const STRIP_CARD_CLASS = "@container/health h-full py-3";
const STRIP_GRID_CLASS =
  "grid min-h-0 flex-1 grid-cols-2 content-center gap-3 sm:grid-cols-3 @max-2xl/health:-my-3 @max-2xl/health:content-center-safe @max-2xl/health:overflow-y-auto @max-2xl/health:py-3 lg:min-[1024px]:@2xl/health:grid-cols-6";
// Shared by the loaded cells and the placeholder ones, so a change to a line's
// size changes both.
const LABEL_CLASS = "text-[0.6875rem] font-medium";
const VALUE_CLASS = "mt-1 text-[0.9375rem] leading-tight font-bold";
const DETAIL_CLASS = "mt-1 text-[0.625rem]";

/**
 * One-line deployment health.
 *
 * Version, uptime and node health are composed here rather than served by
 * `/admin/server/status`: the build info and the node list already have their
 * own endpoints, and duplicating them into the status payload would give the
 * dashboard two answers that can disagree.
 */
export function HealthStripWidget() {
  const t = useT();
  const statusQuery = useAdminServerStatus();
  const buildQuery = useBuildInfo();
  const nodesQuery = useAdminNodes();

  const status = statusQuery.data;
  const health = status?.health;
  const buildNumber = buildQuery.data?.build_number ?? 0;
  const versionDisplay =
    buildQuery.data?.display || t("web.admin.dashboard.widgets.healthStrip.versionUnknown");
  // Only a successful response may claim "none": while the node list is
  // loading or failed, node status is unknown, and "this server transcodes"
  // would be an invented answer.
  const nodesReady = nodesQuery.isSuccess;
  const nodes = nodesQuery.data ?? [];
  // A disabled node is not expected to be healthy, so it belongs in neither
  // half of the ratio: counting it in the denominator would report a warning
  // ("0/1") for a deployment whose only node was deliberately taken out.
  const enabledNodes = nodes.filter((node) => node.enabled);
  const healthyNodes = enabledNodes.filter((node) => node.healthy).length;

  if (statusQuery.isLoading) {
    return (
      <Card className={STRIP_CARD_CLASS} aria-busy="true">
        <PlaceholderCells />
      </Card>
    );
  }

  if (statusQuery.error || !status) {
    // Keeps the loading strip's height, so a failed request, or a retry after
    // one, doesn't move the widgets below on narrow screens.
    return (
      <Card className={cn(STRIP_CARD_CLASS, "relative")}>
        <PlaceholderCells className="invisible" />
        <div className="absolute inset-0 flex items-center justify-center px-6">
          <SectionError message={t("web.admin.dashboard.widgets.healthStrip.loadFailed")} />
        </div>
      </Card>
    );
  }

  return (
    // One row tall by default, so the card's own padding is the compact one the
    // loading skeleton has always promised rather than the Card default. Six
    // columns need the 12-column layout's lg-and-1024px pair (see app.css) and
    // a card at least 42rem wide: the window alone ignores a strip resized to
    // half the row. 42rem still gives a full-width strip six at a 1024px
    // window, and rem keeps the cells' room for their rem-sized text the same
    // at any browser font size. Three columns wrap to a second line of cells,
    // which a one-row strip scrolls to rather than spilling into the widget
    // below; safe centering keeps the first line reachable. The scroller takes
    // over the card's vertical padding, since a line of cells is a little
    // taller than the row leaves inside it and would otherwise lose its bottom
    // edge. Because that second line can be out of view, a cell with a warning
    // or error moves ahead of the healthy ones there (see HealthCell), so the
    // visible line never looks healthy while a cell out of view has a warning or error.
    <Card className={STRIP_CARD_CLASS}>
      <CardContent className={STRIP_GRID_CLASS}>
        <HealthCell
          icon={Tag}
          label={t("web.admin.dashboard.widgets.healthStrip.version")}
          value={buildNumber > 0 ? `${buildNumber} · ${versionDisplay}` : versionDisplay}
          detail={
            buildQuery.data?.dirty
              ? t("web.admin.dashboard.widgets.healthStrip.dirtyBuild")
              : undefined
          }
        />
        <HealthCell
          icon={Clock}
          label={t("web.admin.dashboard.widgets.healthStrip.uptime")}
          value={formatUptime(status.started_at)}
          detail={
            status.restart_required
              ? t("web.admin.dashboard.widgets.healthStrip.restartRequired")
              : undefined
          }
          tone={status.restart_required ? "warn" : undefined}
        />
        <DependencyCell icon={Database} label={POSTGRES} component={health?.postgres} />
        <DependencyCell icon={Zap} label={REDIS} component={health?.redis} />
        <HealthCell
          icon={Server}
          label={t("web.admin.dashboard.widgets.healthStrip.nodes")}
          value={
            !nodesReady
              ? "—"
              : enabledNodes.length === 0
                ? t("web.admin.dashboard.widgets.healthStrip.nodesNone")
                : `${healthyNodes}/${enabledNodes.length}`
          }
          detail={
            !nodesReady
              ? nodesQuery.isError
                ? t("web.admin.dashboard.widgets.healthStrip.nodesUnavailable")
                : undefined
              : enabledNodes.length === 0
                ? t("web.admin.dashboard.widgets.healthStrip.nodesLocal")
                : t("web.admin.dashboard.widgets.healthStrip.nodesHealthy")
          }
          tone={nodesReady && healthyNodes < enabledNodes.length ? "warn" : undefined}
        />
        <HealthCell
          icon={AlertTriangle}
          label={t("web.admin.dashboard.widgets.healthStrip.errors24h")}
          value={health ? health.errors_24h.toLocaleString(formatLocale()) : "—"}
          detail={
            health
              ? t("web.admin.dashboard.widgets.healthStrip.warnings", {
                  count: health.warnings_24h,
                  count_text: health.warnings_24h.toLocaleString(formatLocale()),
                })
              : undefined
          }
          tone={health && health.errors_24h > 0 ? "error" : undefined}
          to="/admin/logs"
        />
      </CardContent>
    </Card>
  );
}

/**
 * Six empty cells in the loaded strip's grid. On narrow screens the rows are
 * content-sized, so these reserve the height the loaded cells will need. Each
 * bar holds a non-breaking space, which gives it the height of a line of the
 * cell's own text at any browser font size. Version and Uptime usually have no
 * detail line, so their cells have none here. `inert` keeps the empty cells away
 * from screen readers, and the grid out of the tab order where it scrolls.
 */
function PlaceholderCells({ className }: { className?: string }) {
  return (
    <CardContent className={cn(STRIP_GRID_CLASS, className)} inert>
      {[false, false, true, true, true, true].map((hasDetail, index) => (
        <CellShell key={index}>
          <Skeleton className={cn(LABEL_CLASS, "w-16 max-w-full")}>&nbsp;</Skeleton>
          <Skeleton className={cn(VALUE_CLASS, "w-20 max-w-full")}>&nbsp;</Skeleton>
          {hasDetail ? (
            <Skeleton className={cn(DETAIL_CLASS, "w-14 max-w-full")}>&nbsp;</Skeleton>
          ) : null}
        </CellShell>
      ))}
    </CardContent>
  );
}

/**
 * A dependency reports whether it is configured before whether it is up: a
 * single-node deployment with no Redis is healthy, and rendering that the same
 * as an unreachable Redis would invent an outage.
 */
function DependencyCell({
  icon,
  label,
  component,
}: {
  icon: ComponentType<{ className?: string }>;
  label: string;
  component: AdminHealthComponent | undefined;
}) {
  const t = useT();
  if (!component) {
    return <HealthCell icon={icon} label={label} value="—" />;
  }
  if (!component.configured) {
    return (
      <HealthCell
        icon={icon}
        label={label}
        value={t("web.admin.dashboard.widgets.healthStrip.notConfigured")}
        detail={t("web.admin.dashboard.widgets.healthStrip.optional")}
      />
    );
  }
  if (!component.ok) {
    return (
      <HealthCell
        icon={icon}
        label={label}
        value={t("web.admin.dashboard.widgets.healthStrip.unreachable")}
        tone="error"
      />
    );
  }
  return (
    <HealthCell
      icon={icon}
      label={label}
      value={t("web.admin.dashboard.widgets.healthStrip.ok")}
      detail={component.latency_ms === undefined ? undefined : formatLatency(component.latency_ms)}
    />
  );
}

function HealthCell({
  icon: Icon,
  label,
  value,
  detail,
  tone,
  to,
}: {
  icon: ComponentType<{ className?: string }>;
  label: string;
  value: string;
  detail?: string;
  tone?: "warn" | "error";
  to?: string;
}) {
  // Text sizes are rem, like the dashboard row and the cell padding: a smaller
  // browser font shrinks those, and px text would then outgrow the row. A long
  // label truncates like the value rather than wrapping, which would make the
  // cell taller than the one-row card, and the icon keeps its size.
  const body = (
    <>
      <div className={cn("text-muted-foreground flex items-center gap-1.5", LABEL_CLASS)}>
        <Icon className="h-3.5 w-3.5 shrink-0" />
        <span className="truncate" title={label}>
          {label}
        </span>
      </div>
      <div
        className={cn(
          "truncate tabular-nums",
          VALUE_CLASS,
          tone === "error" && "text-destructive-label",
          tone === "warn" && "text-warning-label",
        )}
        title={value}
      >
        {value}
      </div>
      {detail ? (
        <div className={cn("text-muted-foreground truncate", DETAIL_CLASS)}>{detail}</div>
      ) : null}
    </>
  );

  // Only in the narrow strip of the fixed-row layout, where the cells wrap to
  // a line that can be scrolled out of view: errors first, then warnings, each
  // in their usual order. The six-column strip shows every cell, and below the
  // lg-and-1024px pair rows are content-sized, so both keep the fixed order. A
  // two-row narrow strip has room for both lines but still reorders: the cell
  // can't see the widget's row count.
  const order = cn(
    tone === "error" && "lg:min-[1024px]:@max-2xl/health:-order-2",
    tone === "warn" && "lg:min-[1024px]:@max-2xl/health:-order-1",
  );

  return (
    <CellShell to={to} className={order}>
      {body}
    </CellShell>
  );
}

function CellShell({
  to,
  className: extra,
  children,
}: {
  to?: string;
  className?: string;
  children: ReactNode;
}) {
  const className = cn("bg-surface border-border min-w-0 rounded-lg border p-2.5", extra);
  if (to) {
    return (
      <Link to={to} className={cn(className, "hover:bg-surface-hover transition-colors")}>
        {children}
      </Link>
    );
  }
  return <div className={className}>{children}</div>;
}
