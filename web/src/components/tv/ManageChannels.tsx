import { useContext, useEffect, useState } from "react";
import { useInfiniteQuery, useMutation, useQuery } from "@tanstack/react-query";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import { Pencil, Plus, Trash2 } from "lucide-react";
import {
  deletePersonalChannel,
  fetchPersonalChannel,
  listPersonalChannels,
  type PersonalChannel,
} from "@/api/v2/personalChannels";
import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { isInvalidTVCursor, readTVChannels } from "@/api/v2/tv";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { ToggleRow } from "@/components/collections/fields/ToggleRow";
import { RowOriginBadge } from "@/components/homeRows/RowOriginBadge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { TablePagination } from "@/components/ui/pagination";
import { Switch } from "@/components/ui/switch";
import { tvKeys, useLiveTVAvailable, useTVProfileId } from "@/hooks/queries/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { SEARCH_MAX_CHARS } from "@/lib/tv/search";
import { channelName, SEPARATOR } from "./channelName";
import { ChannelActionsContext, useRefreshChannels } from "./useChannelActions";

function LoadError({ error, retry }: { error: unknown; retry: () => void }) {
  const t = useT();
  return (
    <div role="alert" className="grid justify-items-start gap-2 text-sm">
      <p>{v2ErrorText(error, t("web.tv.personal.loadFailed"))}</p>
      <Button variant="outline" size="sm" onClick={retry}>
        {t("common.tryAgain")}
      </Button>
    </div>
  );
}

const SERVER_PAGE_SIZE = 50;

export function ServerChannels() {
  const t = useT();
  const profileId = useTVProfileId();
  const { showServerChannels } = useLiveTVAvailable();
  const { visibility } = useContext(ChannelActionsContext);
  const [search, setSearch] = useState("");
  const [hiddenOnly, setHiddenOnly] = useState(false);
  const q = useDebounce(search.trim(), 250);
  // Hold only the page being managed. A visibility change must not refetch
  // every earlier page of a large lineup, or append rows from an old revision.
  const [place, setPlace] = useState<{
    q: string;
    hiddenOnly: boolean;
    offset: number;
    cursor?: string;
  }>({ q, hiddenOnly, offset: 0 });
  if (place.q !== q || place.hiddenOnly !== hiddenOnly) setPlace({ q, hiddenOnly, offset: 0 });
  const list = useQuery({
    queryKey: [...tvKeys.lineup(profileId), "manage", place],
    queryFn: async ({ signal }) => {
      const read = (cursor?: string, offset?: number) =>
        readTVChannels(
          {
            manage: true,
            limit: SERVER_PAGE_SIZE,
            ...(place.hiddenOnly ? { hidden_only: true } : {}),
            ...(place.q ? { q: place.q } : {}),
            ...(cursor ? { cursor } : offset ? { offset } : {}),
          },
          signal,
        );
      let page;
      try {
        page = await read(place.cursor, place.offset);
      } catch (error) {
        if (!place.cursor || !isInvalidTVCursor(error)) throw error;
        page = await read(undefined, place.offset);
      }
      if (!page.items.length && page.position?.previous_cursor)
        return read(page.position.previous_cursor);
      return page;
    },
    retry: false,
    gcTime: 0,
  });
  const offset = list.data?.position?.offset ?? 0;
  const total = list.data?.position?.total ?? 0;
  const next = list.data?.page?.next_cursor;
  if (!visibility) return null;
  const busy = visibility.pending || list.isFetching;
  return (
    <div className="grid min-w-0 gap-4 pt-2">
      <ToggleRow
        label={t("web.tv.personal.showServer")}
        help={t("web.tv.personal.showHelp")}
        checked={showServerChannels}
        disabled={visibility.pending}
        onCheckedChange={(show) => visibility.set({ show })}
      >
        {!showServerChannels && (
          <p className="text-muted-foreground bg-muted rounded-lg p-3 text-sm">
            {t("web.tv.personal.serverOff")}
          </p>
        )}
      </ToggleRow>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <Input
          type="search"
          className="min-w-28 flex-1"
          maxLength={SEARCH_MAX_CHARS}
          aria-label={t("web.tv.personal.search")}
          placeholder={t("web.tv.personal.search")}
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
        <Button
          variant={hiddenOnly ? "default" : "outline"}
          aria-pressed={hiddenOnly}
          onClick={() => setHiddenOnly(!hiddenOnly)}
        >
          {t("web.tv.collections.hidden")}
        </Button>
      </div>
      {list.isError ? (
        <LoadError error={list.error} retry={() => void list.refetch()} />
      ) : list.isPending ? (
        <p role="status">{t("common.loading")}</p>
      ) : !list.data.items.length ? (
        <p className="text-muted-foreground text-sm">
          {q
            ? t("web.tv.search.empty.title")
            : hiddenOnly
              ? t("web.tv.personal.noHidden")
              : t("web.tv.personal.noServer")}
        </p>
      ) : (
        <>
          <p className="text-muted-foreground text-sm">{t("web.tv.personal.shown")}</p>
          {total > SERVER_PAGE_SIZE && (
            <TablePagination
              page={Math.floor(offset / SERVER_PAGE_SIZE)}
              pageSize={SERVER_PAGE_SIZE}
              total={total}
              isFetching={list.isFetching}
              cursorPage={{ hasMore: !!next, before: offset, rowCount: list.data.items.length }}
              onPageChange={(index) => {
                const to = index * SERVER_PAGE_SIZE;
                setPlace({
                  q,
                  hiddenOnly,
                  offset: to,
                  cursor:
                    to > offset ? next : to > 0 ? list.data.position?.previous_cursor : undefined,
                });
              }}
            />
          )}
          <ul className="list-none divide-y" aria-busy={list.isFetching}>
            {list.data.items.map((channel) => (
              <li key={channel.id} className="flex items-center gap-3 py-3">
                <div className="min-w-0 flex-1">
                  <p className="text-sm font-medium wrap-anywhere" dir="auto">
                    {channelName(channel)}
                  </p>
                  <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-2 text-xs">
                    <RowOriginBadge origin="server" />
                    {channel.hidden && t("web.tv.collections.hidden")}
                  </div>
                </div>
                <Switch
                  checked={!channel.hidden}
                  aria-label={channelName(channel)}
                  disabled={busy}
                  onCheckedChange={(shown) =>
                    visibility.set({ channelId: channel.id, hidden: !shown })
                  }
                />
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}

function DeleteChannel({ id, onClose }: { id: string; onClose: () => void }) {
  const t = useT();
  const profile = useTVProfileId();
  const [context] = useState(captureProfileRequestContext);
  const refresh = useRefreshChannels();
  // Freeze the validator and the name together for the lifetime of this confirmation.
  const detail = useQuery({
    queryKey: ["tv", profile, "confirm-delete", id],
    queryFn: ({ signal }) => fetchPersonalChannel(id, signal),
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
  });
  const remove = useMutation({
    retry: false,
    networkMode: "always",
    mutationFn: (etag: string) =>
      deletePersonalChannel(context?.profileId === profile ? context : null, id, etag),
    onSettled: () => (context && isCapturedProfileAuthorityActive(context) ? refresh() : undefined),
    onSuccess: onClose,
  });
  if (detail.isPending) return <p role="status">{t("common.loading")}</p>;
  if (detail.isError) return <LoadError error={detail.error} retry={() => void detail.refetch()} />;
  const conflict = remove.error instanceof V2ProblemError && remove.error.status === 412;
  return (
    <ConfirmDialog
      open
      title={t("web.tv.personal.deleteTitle", { name: detail.data.channel.name })}
      description={t("web.tv.personal.deleteHelp")}
      variant="destructive"
      confirmLabel={t("web.collections.deleteDialog.delete")}
      onOpenChange={(open) => {
        if (!open && !remove.isPending) onClose();
      }}
      onConfirm={(event) => {
        event.preventDefault();
        remove.mutate(detail.data.etag);
      }}
      isPending={remove.isPending}
      confirmDisabled={conflict}
      error={
        conflict
          ? t("web.tv.personal.deleteConflict")
          : remove.error
            ? v2ErrorText(remove.error, t("web.tv.personal.saveFailed"))
            : null
      }
    />
  );
}

export interface PersonalChannelActions {
  onNew?: () => void;
  waitingFor?: string;
  onReady?: (id: string) => void;
  onLeave?: () => void;
}

export function OwnedChannels({ onNew, waitingFor, onReady, onLeave }: PersonalChannelActions) {
  const t = useT();
  const profileId = useTVProfileId();
  const { edit } = useContext(ChannelActionsContext);
  const [deleting, setDeleting] = useState<string>();
  const list = useInfiniteQuery({
    queryKey: tvKeys.personal(profileId),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => listPersonalChannels(pageParam, signal),
    getNextPageParam: (page) => page.page?.next_cursor ?? undefined,
    refetchInterval: ({ state }) =>
      state.data?.pages.some((page) =>
        page.items.some((channel) => channel.build_state === "pending"),
      )
        ? 2500
        : false,
    gcTime: 0,
    retry: false,
  });
  const rows = list.data?.pages.flatMap((page) => page.items) ?? [];
  // A timed-out delete can already have committed. Once a fresh list
  // no longer holds the channel, dismiss the obsolete confirmation.
  if (deleting && list.isSuccess && !rows.some((channel) => channel.id === deleting))
    setDeleting(undefined);
  const ready =
    waitingFor &&
    rows.some((channel) => channel.id === waitingFor && channel.build_state === "ready");
  useEffect(() => {
    if (ready && waitingFor && !list.isFetching && !list.isError) onReady?.(waitingFor);
  }, [ready, waitingFor, onReady, list.isFetching, list.isError]);
  const status = (state: PersonalChannel["build_state"]) => {
    switch (state) {
      case "pending":
        return t("web.tv.personal.pending");
      case "failed":
        return t("web.tv.personal.failed");
      case "needs_attention":
        return t("web.tv.personal.needsAttention");
      case "ready":
        return null;
    }
  };
  return (
    <div className="grid min-w-0 gap-3 pt-2">
      {onNew && (
        <Button variant="outline" onClick={onNew}>
          <Plus aria-hidden />
          {t("web.tv.personal.new")}
        </Button>
      )}
      {list.isError ? (
        <LoadError error={list.error} retry={() => void list.refetch()} />
      ) : list.isPending ? (
        <p role="status">{t("common.loading")}</p>
      ) : !rows.length ? (
        <p className="text-muted-foreground text-sm">{t("web.tv.personal.emptyMine")}</p>
      ) : (
        <>
          <ul className="list-none divide-y">
            {rows.map((channel) => (
              <li key={channel.id} className="flex items-center gap-2 py-3">
                <div className="min-w-0 flex-1">
                  <p className="text-sm font-medium wrap-anywhere" dir="auto">
                    {channel.name}
                  </p>
                  <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-2 text-xs">
                    <RowOriginBadge origin="yours" />
                    <span role="status">{status(channel.build_state)}</span>
                  </div>
                </div>
                {edit && (
                  <>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={t("web.collections.pageActions.edit") + SEPARATOR + channel.name}
                      onClick={() => edit(channel.id)}
                    >
                      <Pencil aria-hidden />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={
                        t("web.collections.deleteDialog.delete") + SEPARATOR + channel.name
                      }
                      onClick={() => {
                        onLeave?.();
                        setDeleting(channel.id);
                      }}
                    >
                      <Trash2 aria-hidden />
                    </Button>
                  </>
                )}
              </li>
            ))}
          </ul>
          {list.hasNextPage && (
            <Button
              variant="outline"
              disabled={list.isFetching}
              onClick={() => void list.fetchNextPage()}
            >
              {t("web.tv.onNow.showMore")}
            </Button>
          )}
        </>
      )}
      {deleting && (
        <DeleteChannel id={deleting} key={deleting} onClose={() => setDeleting(undefined)} />
      )}
    </div>
  );
}
