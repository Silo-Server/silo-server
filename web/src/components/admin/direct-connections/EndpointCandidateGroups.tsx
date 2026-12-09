import type { components } from "@/api/v2/schema";
import { Badge } from "@/components/ui/badge";
import { Skeleton } from "@/components/ui/skeleton";
import type { DirectConnectionsHostStatus } from "@/hooks/queries/admin/directConnections";
import { useT, type MessageKey } from "@/i18n";

import { ENV_DIRECT_UDP_PORT } from "./hostLabels";

type Candidate = components["schemas"]["DirectConnectionsEndpointCandidate"];
type CandidateSource = Candidate["source"];

type Group = "announced" | "derived" | "detected";

interface SourceLook {
  group: Group;
  label: MessageKey;
  /** Tint of the badge; the default is the plain outline badge. */
  tone?: "info" | "warning";
}

/** How each source shows: its group, its badge text and tint. */
const SOURCES: Record<CandidateSource, SourceLook> = {
  announced: {
    group: "announced",
    label: "web.admin.settings.network.direct.addresses.source.announced",
  },
  port_mapping: {
    group: "derived",
    label: "web.admin.settings.network.direct.addresses.source.portMapping",
    tone: "info",
  },
  stun: {
    group: "derived",
    label: "web.admin.settings.network.direct.addresses.source.stun",
    tone: "info",
  },
  stun_local_port: {
    group: "derived",
    label: "web.admin.settings.network.direct.addresses.source.stunLocalPort",
    tone: "warning",
  },
  local: {
    group: "detected",
    label: "web.admin.settings.network.direct.addresses.source.local",
  },
  unknown: { group: "detected", label: "web.admin.settings.network.direct.state.unknown" },
};

const TONE_CLASS = {
  info: "border-info/25 bg-info/10 text-info-label",
  warning: "border-warning/25 bg-warning/10 text-warning-label",
} as const;

/** A source this build does not know shows as unknown. */
function lookOf(source: string): SourceLook {
  return SOURCES[source as CandidateSource] ?? SOURCES.unknown;
}

function AddressRow({ candidate }: { candidate: Candidate }) {
  const t = useT();
  const look = lookOf(candidate.source);
  return (
    <li className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 py-1.5">
      <span dir="ltr" className="font-mono text-xs wrap-anywhere [unicode-bidi:isolate]">
        {candidate.endpoint}
      </span>
      <Badge variant="outline" className={look.tone ? TONE_CLASS[look.tone] : "font-normal"}>
        {t(look.label)}
      </Badge>
    </li>
  );
}

export interface EndpointCandidateGroupsProps {
  loading: boolean;
  host: DirectConnectionsHostStatus | undefined;
}

/**
 * The addresses this server offers devices, in three groups: the administrator's announced
 * endpoints, the addresses derived from the UDP port, and the addresses found on this server.
 * Rows keep the engine's order inside a group, an empty group is hidden, and an address that
 * shows twice shows once per occurrence.
 */
export function EndpointCandidateGroups({ loading, host }: EndpointCandidateGroupsProps) {
  const t = useT();
  const items = host?.endpoint_candidates?.items ?? [];
  const port = host?.knobs.find((knob) => knob.env === ENV_DIRECT_UDP_PORT)?.effective ?? "";
  const groups: { group: Group; heading: string }[] = [
    {
      group: "announced",
      heading: t("web.admin.settings.network.direct.addresses.group.announced"),
    },
    {
      group: "derived",
      heading: t("web.admin.settings.network.direct.addresses.group.derived", { port }),
    },
    {
      group: "detected",
      heading: t("web.admin.settings.network.direct.addresses.group.detected"),
    },
  ];

  return (
    <div className="space-y-3 py-4">
      <div className="space-y-1.5">
        <h4 className="font-medium">{t("web.admin.settings.network.direct.addresses.title")}</h4>
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.network.direct.addresses.description")}
        </p>
      </div>
      {loading ? (
        <Skeleton className="h-16 w-full" aria-busy="true" />
      ) : items.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.settings.network.direct.reason.not_available")}
        </p>
      ) : (
        groups.map(({ group, heading }) => {
          const rows = items.filter((candidate) => lookOf(candidate.source).group === group);
          if (rows.length === 0) return null;
          return (
            <div key={group} className="space-y-1">
              <h5 className="text-muted-foreground text-xs font-medium">{heading}</h5>
              <ul className="divide-border divide-y">
                {rows.map((candidate, index) => (
                  <AddressRow key={`${candidate.endpoint}/${index}`} candidate={candidate} />
                ))}
              </ul>
            </div>
          );
        })
      )}
    </div>
  );
}
