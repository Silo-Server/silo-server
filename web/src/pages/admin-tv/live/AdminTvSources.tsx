import { useId, useRef, useState, type ReactNode } from "react";
import { Antenna, CalendarClock, Gauge, Plus, Radio } from "lucide-react";
import { Link, useNavigate, useSearchParams } from "react-router";
import { toast } from "sonner";

import { adminTvScope, captureAdminTvAuthority, isTvEditConflict } from "@/api/v2/adminTv";
import {
  updateAdminTvGuideSource,
  updateAdminTvSource,
  type AdminTvGuideSource,
  type AdminTvSource,
} from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { PageHeader } from "@/components/page/PageHeader";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { Switch } from "@/components/ui/switch";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useAdminTvSettings, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { TabCount } from "@/pages/admin-downloads/controls";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { useSingleFlight } from "../useGuardedEditor";
import { useWarnSharedNumbers } from "../useWarnSharedNumbers";
import { useAdminTvGuideSources, useAdminTvLiveCounts, useAdminTvSources } from "./liveQueries";
import { JUST_ADDED } from "./justAdded";
import { counted, guideSourceHref, isNotInBuild, KIND_TEXT, sourceHref } from "./liveText";
import {
  failureReason,
  lostListings,
  sourceDate,
  sourceStateText,
  type AnySource,
} from "./sourceHealth";
import { LiveSetupSteps } from "./LiveSetupSteps";
import { LiveHeldNotice, LiveNotInBuild, LiveOffNotice, SourceSwitchConfirm } from "./LiveNotices";
import { NewSourceDialog, type NewSourceKind } from "./NewSourceDialog";
import { PerformancePanel } from "./PerformancePanel";
import { SourceAddress } from "./StoredAddress";
import { StreamsPanel } from "./StreamsPanel";

export default function AdminTvSources() {
  useAuth();
  return <SourcesPage key={adminTvScope()} />;
}

function SourcesPage() {
  const t = useT();
  useDocumentTitle(t("web.admin.tv.setup.sources"));
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const tab = params.get("tab");
  const selected = tab === "guides" || tab === "watching" || tab === "playback" ? tab : "channels";
  const sources = useAdminTvSources();
  const guides = useAdminTvGuideSources();
  const live = useAdminTvLiveCounts();
  // The lineup says whether a channel's source is on, and access counts by it.
  const invalidate = useInvalidateAdminTv();
  const [adding, setAdding] = useState<NewSourceKind | null>(null);
  const [switching, setSwitching] = useState<{ source: AdminTvSource; enabled: boolean } | null>(
    null,
  );
  // A build without the live part answers every list the same way: one notice, no retry.
  const notInBuild = isNotInBuild(sources.error) || isNotInBuild(guides.error);
  const opener = useRef<HTMLButtonElement | null>(null);
  const toggling = useSingleFlight();
  const warnShared = useWarnSharedNumbers();
  const sourcesHeading = useId();
  const guidesHeading = useId();
  const streamsHeading = useId();
  const playbackHeading = useId();

  /** Turns one row on or off under the validator it was listed with. */
  const toggle = (write: () => Promise<unknown>) =>
    toggling.run(async () => {
      try {
        await write();
      } catch (err) {
        toast.error(
          isTvEditConflict(err)
            ? t("web.admin.tv.live.sources.changedElsewhere")
            : readableErrorText(err, t("web.admin.tv.common.actionFailed")),
        );
      }
      await invalidate();
    });

  const add = (kind: NewSourceKind, variant: "default" | "outline" = "default") => (
    <Button
      type="button"
      variant={variant}
      size={variant === "outline" ? "sm" : "default"}
      onClick={(event) => {
        opener.current = event.currentTarget;
        setAdding(kind);
      }}
    >
      <Plus className="size-4" aria-hidden="true" />
      {t(kind === "guide" ? "web.admin.tv.live.sources.addGuide" : "web.admin.tv.live.sources.add")}
    </Button>
  );

  const tabs = [
    {
      value: "channels",
      label: t("web.admin.tv.nav.channels"),
      icon: Antenna,
      count: sources.data?.length,
    },
    {
      value: "guides",
      label: t("web.admin.tv.setup.guideTab"),
      icon: CalendarClock,
      count: guides.data?.length,
    },
    {
      value: "watching",
      label: t("web.admin.tv.setup.watching"),
      icon: Radio,
      count: live.streams,
    },
    {
      value: "playback",
      label: t("web.admin.tv.live.performance.title"),
      icon: Gauge,
      count: undefined,
    },
  ];

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <PageHeader
        title={t("web.admin.tv.setup.sources")}
        subtitle={t("web.admin.tv.live.sources.subtitle")}
        actions={
          notInBuild || selected === "watching" || selected === "playback"
            ? undefined
            : add(selected === "guides" ? "guide" : "tuner")
        }
      />

      {notInBuild ? <LiveNotInBuild /> : null}
      {notInBuild ? null : (
        <Tabs
          value={selected}
          onValueChange={(next) => {
            const search = new URLSearchParams(params);
            if (next === "channels") search.delete("tab");
            else search.set("tab", next);
            setParams(search, { replace: true });
          }}
          className="gap-5"
        >
          <TabsList
            variant="line"
            className="border-border w-full justify-start overflow-x-auto overflow-y-hidden border-b"
          >
            {tabs.map(({ value, label, icon: Icon, count }) => (
              <TabsTrigger key={value} value={value} className="flex-none gap-2 px-3">
                <Icon aria-hidden="true" />
                {label}
                {count === undefined ? null : <TabCount count={count} />}
              </TabsTrigger>
            ))}
          </TabsList>
          {/* The steps say what to turn on; without a source there is nothing for the notice to be about. */}
          {sources.data?.length === 0 ? null : <LiveOffNotice />}
          <LiveHeldNotice />
          <TabsContent value="channels" className="space-y-5">
            {sources.data && guides.data ? (
              <LiveSetupSteps
                sources={sources.data}
                guides={guides.data}
                addSource={add("tuner", "outline")}
                addGuide={add("guide", "outline")}
              />
            ) : null}
            <DetailCard
              title={t("web.admin.tv.live.sources.channelSources")}
              headingId={sourcesHeading}
              description={t("web.admin.tv.live.sources.channelSourcesHelp")}
            >
              <SourceRows
                query={sources}
                empty={{
                  icon: (
                    <Antenna className="text-muted-foreground mx-auto size-7" aria-hidden="true" />
                  ),
                  title: t("web.admin.tv.live.sources.empty.title"),
                  body: t("web.admin.tv.live.sources.empty.body"),
                }}
                row={(source: AdminTvSource) => ({
                  id: source.id,
                  href: sourceHref(source.id),
                  name: source.name,
                  badge: t(KIND_TEXT[source.kind]),
                  facts: [
                    t("web.admin.tv.live.channels.summary", {
                      ...counted(source.channel_count),
                      on: counted(source.enabled_count).count_text,
                      guide: counted(source.mapped_count).count_text,
                    }),
                    t("web.admin.tv.live.sources.streamLimit", counted(source.stream_limit)),
                  ],
                  source,
                  // Asked first: on publishes its channels, off ends its streams.
                  onToggle: (enabled) => setSwitching({ source, enabled }),
                })}
                disabled={toggling.pending}
              />
            </DetailCard>
          </TabsContent>
          <TabsContent value="guides">
            <DetailCard
              title={t("web.admin.tv.live.sources.guideSources")}
              headingId={guidesHeading}
              description={t("web.admin.tv.live.sources.guideSourcesHelp")}
            >
              <SourceRows
                query={guides}
                empty={{
                  icon: (
                    <CalendarClock
                      className="text-muted-foreground mx-auto size-7"
                      aria-hidden="true"
                    />
                  ),
                  title: t("web.admin.tv.live.sources.emptyGuide.title"),
                  body: t("web.admin.tv.live.sources.emptyGuide.body"),
                }}
                row={(source: AdminTvGuideSource) => ({
                  id: source.id,
                  href: guideSourceHref(source.id),
                  name: source.name,
                  facts: [
                    t("web.admin.tv.live.sources.guideChannels", counted(source.channel_count)),
                    t("web.admin.tv.live.sources.programs", counted(source.program_count)),
                  ],
                  source,
                  onToggle: (enabled) =>
                    toggle(() =>
                      updateAdminTvGuideSource(
                        {
                          value: source,
                          etag: source.etag,
                          profileContext: captureAdminTvAuthority(),
                        },
                        { enabled },
                      ),
                    ),
                })}
                disabled={toggling.pending}
              />
            </DetailCard>
          </TabsContent>
          <TabsContent value="watching">
            <StreamsPanel headingId={streamsHeading} />
          </TabsContent>
          <TabsContent value="playback">
            <PerformancePanel headingId={playbackHeading} />
          </TabsContent>
        </Tabs>
      )}

      {switching ? (
        <SourceSwitchConfirm
          source={switching.source}
          enabled={switching.enabled}
          pending={toggling.pending}
          onClose={() => setSwitching(null)}
          onConfirm={() =>
            void toggle(() =>
              updateAdminTvSource(
                {
                  value: switching.source,
                  etag: switching.source.etag,
                  profileContext: captureAdminTvAuthority(),
                },
                { enabled: switching.enabled },
              ),
            ).then(() => {
              if (switching.enabled)
                void warnShared({ source_id: switching.source.id }, captureAdminTvAuthority());
              setSwitching(null);
            })
          }
        />
      ) : null}

      {adding ? (
        <NewSourceDialog
          initialKind={adding}
          onClose={() => {
            setAdding(null);
            // The dialog unmounts with its focus scope, so focus is handed back here.
            requestAnimationFrame(() => opener.current?.focus());
          }}
          onCreated={(kind, id) => {
            void invalidate();
            navigate(kind === "guide" ? guideSourceHref(id) : sourceHref(id), {
              state: JUST_ADDED,
            });
          }}
        />
      ) : null}
    </div>
  );
}

/** How a source is doing, in its row: why it fails, and when it last worked. */
function SourceState({ source }: { source: AnySource }) {
  const t = useT();
  const importDir = useAdminTvSettings().data?.value.import_dir;
  const reason = failureReason(t, source, importDir);
  const lost = lostListings(source);
  return (
    <>
      <span
        className={cn(
          "grid gap-0.5 text-xs",
          source.status === "failed"
            ? "text-destructive"
            : source.status === "held"
              ? "text-warning-label"
              : "text-muted-foreground",
        )}
      >
        <span>{sourceStateText(t, source)}</span>
        {reason ? <span>{reason}</span> : null}
        {source.status === "failed" && source.last_success_at ? (
          <span className="text-muted-foreground">
            {t("web.admin.tv.live.failing.lastWorkedAt", {
              when: sourceDate(source.last_success_at),
            })}
          </span>
        ) : null}
      </span>
      {lost > 0 ? (
        <span className="text-warning-label text-xs">
          {t("web.admin.tv.live.guide.lost", counted(lost))}
        </span>
      ) : null}
    </>
  );
}

/** A list longer than this has a field to filter it by name. */
const FILTER_ABOVE = 10;

interface Row {
  id: string;
  href: string;
  name: string;
  badge?: string;
  facts: string[];
  source: AnySource;
  onToggle: (enabled: boolean) => void;
}

function SourceRows<T>({
  query,
  row,
  empty,
  disabled,
}: {
  query: { data?: T[]; isError: boolean; isLoading: boolean; refetch: () => unknown };
  row: (item: T) => Row;
  empty: { icon: ReactNode; title: string; body: string };
  disabled: boolean;
}) {
  const t = useT();
  const [typed, setTyped] = useState("");
  // A failed read keeps the rows of the one before it.
  const failure = query.isError ? (
    <div role="alert" className="flex flex-wrap items-center gap-2 p-4 text-sm sm:p-5">
      {t("web.admin.tv.live.sources.loadFailed")}
      <Button type="button" variant="outline" size="sm" onClick={() => void query.refetch()}>
        {t("common.retry")}
      </Button>
    </div>
  ) : null;
  if (!query.data)
    return (
      failure ?? (
        <p role="status" className="text-muted-foreground p-4 text-sm sm:p-5">
          {t("common.loading")}
        </p>
      )
    );
  const filtered = query.data.length > FILTER_ABOVE;
  const lower = (text: string) => text.toLocaleLowerCase(formatLocale());
  const needle = filtered ? lower(typed.trim()) : "";
  const rows = query.data.map(row).filter((item) => lower(item.name).includes(needle));
  return (
    <>
      {failure}
      {filtered ? (
        <div className="px-4 pt-4 sm:px-5">
          <Input
            type="search"
            autoComplete="off"
            className="max-w-sm"
            value={typed}
            aria-label={t("web.admin.tv.live.sources.filterByName")}
            placeholder={t("web.admin.tv.live.sources.filterByName")}
            onChange={(event) => setTyped(event.target.value)}
          />
        </div>
      ) : null}
      {query.data.length === 0 ? (
        <div className="p-6 text-center">
          {empty.icon}
          <h3 className="mt-2 text-sm font-semibold">{empty.title}</h3>
          <p className="text-muted-foreground mx-auto mt-1 max-w-md text-sm">{empty.body}</p>
        </div>
      ) : rows.length === 0 ? (
        <p role="status" className="text-muted-foreground p-4 text-sm sm:p-5">
          {t("web.admin.tv.access.picker.none")}
        </p>
      ) : (
        <ul className="divide-border/70 divide-y">
          {rows.map((item) => (
            <li key={item.id} className="flex items-center gap-3 px-4 py-3 sm:px-5">
              <span
                aria-hidden="true"
                className="bg-muted grid size-10 shrink-0 place-items-center rounded-xl"
              >
                {item.badge ? <Antenna className="size-5" /> : <CalendarClock className="size-5" />}
              </span>
              <Link
                to={item.href}
                className="focus-visible:ring-ring/60 hover:bg-surface-hover -mx-2 grid min-w-0 flex-1 gap-1 rounded-lg px-2 py-1.5 outline-none focus-visible:ring-2"
              >
                <span className="flex flex-wrap items-center gap-2">
                  <span
                    dir="auto"
                    className={cn(
                      "min-w-0 truncate text-sm font-semibold",
                      // The switch says it is off; this is for reading down the list.
                      !item.source.enabled && "text-muted-foreground",
                    )}
                  >
                    {item.name}
                  </span>
                  {item.badge ? <Badge variant="secondary">{item.badge}</Badge> : null}
                  <span className="text-muted-foreground min-w-0 text-xs">
                    <SourceAddress source={item.source} />
                  </span>
                </span>
                <span className="text-muted-foreground text-xs">{item.facts.join(" · ")}</span>
                <SourceState source={item.source} />
              </Link>
              <Switch
                checked={item.source.enabled}
                disabled={disabled}
                aria-label={t("web.admin.tv.live.sources.enable", { name: item.name })}
                onCheckedChange={item.onToggle}
              />
            </li>
          ))}
        </ul>
      )}
    </>
  );
}
