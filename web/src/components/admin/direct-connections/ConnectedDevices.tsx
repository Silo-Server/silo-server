import { useState } from "react";

import { readableErrorText } from "@/api/v2/request";
import { formatRelative } from "@/components/admin/deviceOverrides";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  PEERS_PAGE_SIZE,
  useDirectConnectionPeerList,
} from "@/hooks/queries/admin/directConnections";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";

const SEARCH_DEBOUNCE_MS = 250;

/**
 * The devices with a direct path to this server. The list is live, including the pages Load more
 * added, and a search loads its own list when the text changes.
 */
export function ConnectedDevices() {
  const t = useT();
  const [search, setSearch] = useState("");
  const debouncedSearch = useDebounce(search, SEARCH_DEBOUNCE_MS);
  const list = useDirectConnectionPeerList(debouncedSearch);
  const searching = debouncedSearch.trim() !== "";
  // The field shows once the list needs more than one page, and stays for the visit, so it is not
  // taken away while the admin is using it.
  const [searchShown, setSearchShown] = useState(false);
  if (!searchShown && (list.liveTotal ?? 0) > PEERS_PAGE_SIZE) setSearchShown(true);
  const showSearch = searchShown || search !== "";
  const listShown = !list.isLoading && !list.error;
  const searchLabel = t("web.admin.settings.network.direct.connected.searchLabel");

  return (
    <div className="space-y-2 py-4">
      <h4 className="font-medium">{t("web.admin.settings.network.direct.connected.title")}</h4>
      {showSearch ? (
        <Input
          type="search"
          autoComplete="off"
          aria-label={searchLabel}
          placeholder={searchLabel}
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
      ) : null}
      {list.isLoading ? (
        <Skeleton className="h-12 w-full" aria-busy="true" />
      ) : list.error ? (
        <div className="flex flex-wrap items-center gap-3">
          <p className="text-destructive text-sm" role="alert">
            {readableErrorText(list.error, t("web.common.ui.loadError.generic"))}
          </p>
          <Button variant="outline" size="sm" disabled={list.isRetrying} onClick={list.retry}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : list.rows.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          {searching
            ? t("web.admin.settings.network.direct.connected.noMatch", {
                query: debouncedSearch.trim(),
              })
            : t("web.admin.settings.network.direct.connected.emptyOnThisServer")}
        </p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("web.admin.settings.network.direct.connected.device")}</TableHead>
              <TableHead>{t("web.admin.settings.network.direct.connected.account")}</TableHead>
              <TableHead>{t("web.admin.settings.network.direct.connected.peerEndpoint")}</TableHead>
              <TableHead>
                {t("web.admin.settings.network.direct.connected.connectedSince")}
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {list.rows.map((peer) => (
              <TableRow key={`${peer.user_id}/${peer.device_id}`}>
                <TableCell className="max-w-48">
                  <span dir="auto" className="block w-fit max-w-full truncate">
                    {peer.device_name || peer.device_id}
                  </span>
                </TableCell>
                <TableCell>{peer.username || peer.user_id}</TableCell>
                <TableCell className="font-mono text-xs whitespace-nowrap">
                  <span dir="ltr">{peer.peer_endpoint}</span>
                </TableCell>
                <TableCell className="whitespace-nowrap">
                  {formatRelative(peer.connected_at)}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
      {listShown && list.loadMoreError ? (
        <p className="text-destructive text-sm" role="alert">
          {readableErrorText(list.loadMoreError, t("web.common.ui.loadError.generic"))}
        </p>
      ) : null}
      {listShown && list.hasMore ? (
        <div className="flex flex-wrap items-center justify-between gap-3 text-xs">
          <span className="text-muted-foreground tabular-nums">
            {t("web.admin.settings.network.direct.connected.showing", {
              count: list.total ?? list.rows.length,
              shown: list.rows.length,
              count_text: list.total ?? list.rows.length,
            })}
          </span>
          <Button variant="outline" size="sm" disabled={list.isLoadingMore} onClick={list.loadMore}>
            {list.isLoadingMore
              ? t("web.common.ui.loadMore.loading")
              : t("web.common.ui.loadMore.button")}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
