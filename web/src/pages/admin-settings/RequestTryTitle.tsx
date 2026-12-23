import { useId, useState, type ReactNode } from "react";

import type { RequestRouteMediaType, RequestRouteTitle } from "@/api/v2/adminRequests";
import { SettingsSubheading } from "@/components/settings/SettingsSubheading";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useRequestRouteTitles } from "@/hooks/queries/admin/requests";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";

const MAX_RESULTS = 6;
const ANYONE = "__anyone__";

/** What an administrator tries the rules on. */
export interface TriedTitle {
  title: RequestRouteTitle;
  /** The account that asks; undefined for anyone. */
  requesterUserId?: number;
}

/** What the rules make of a tried title, or that it is not known yet. */
export function TriedResult<T>({
  query,
  children,
}: {
  query: { isPending: boolean; isError: boolean; error: Error | null; data: T | undefined };
  children: (data: T) => ReactNode;
}) {
  const t = useT();
  return (
    <div
      aria-live="polite"
      className="border-border/70 bg-foreground/[0.02] mt-3 space-y-2 rounded-xl border p-3 text-sm"
    >
      {query.data !== undefined && !query.isError ? (
        children(query.data)
      ) : query.isError ? (
        <p className="text-destructive text-xs">
          {query.error?.message || t("web.admin.settings.requests.preview.failed")}
        </p>
      ) : (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.requests.preview.checking")}
        </p>
      )}
    </div>
  );
}

/**
 * Try a title: search TMDB and pick who asks. Works whether or not requests
 * are turned on.
 */
export function TryTitle({
  mediaType,
  users,
  caption,
  children,
}: {
  mediaType: RequestRouteMediaType;
  users: readonly { id: number; username: string }[];
  caption: string;
  children: (tried: TriedTitle) => ReactNode;
}) {
  const t = useT();
  const requesterId = useId();
  const [query, setQuery] = useState("");
  const [picked, setPicked] = useState<RequestRouteTitle | null>(null);
  const [requester, setRequester] = useState(ANYONE);
  const debounced = useDebounce(query, 300);
  const search = useRequestRouteTitles(mediaType, debounced, { enabled: picked === null });
  const results = (search.data ?? []).slice(0, MAX_RESULTS);
  const searching = picked === null && debounced.trim().length > 1;

  return (
    <div className="pb-3.5">
      <SettingsSubheading caption={caption}>
        {t("web.admin.settings.requests.preview.heading")}
      </SettingsSubheading>
      <div className="flex flex-col gap-3 pt-2 sm:flex-row sm:items-start">
        <Input
          type="search"
          aria-label={t("web.admin.settings.requests.preview.search", { media_type: mediaType })}
          placeholder={t("web.admin.settings.requests.preview.search", { media_type: mediaType })}
          value={query}
          onChange={(event) => {
            setQuery(event.target.value);
            setPicked(null);
          }}
          className="sm:flex-1"
        />
        <div className="flex shrink-0 flex-col gap-1">
          <div className="flex items-center gap-2 sm:justify-end">
            <label htmlFor={requesterId} className="text-muted-foreground shrink-0 text-xs">
              {t("web.admin.settings.requests.preview.requestedBy")}
            </label>
            <Select value={requester} onValueChange={setRequester}>
              <SelectTrigger id={requesterId} className="w-40">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={ANYONE}>
                  {t("web.admin.settings.requests.preview.anyone")}
                </SelectItem>
                {users.map((user) => (
                  <SelectItem key={user.id} value={String(user.id)}>
                    {user.username}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.settings.requests.preview.requesterHint")}
          </p>
        </div>
      </div>

      {searching ? (
        search.isLoading ? (
          <p className="text-muted-foreground pt-2 text-xs">
            {t("web.admin.settings.requests.preview.searching")}
          </p>
        ) : search.isError ? (
          <p className="text-destructive pt-2 text-xs">
            {search.error instanceof Error
              ? search.error.message
              : t("web.admin.settings.requests.preview.searchFailed")}
          </p>
        ) : results.length === 0 ? (
          <p className="text-muted-foreground pt-2 text-xs">
            {t("web.admin.settings.requests.preview.noMatches")}
          </p>
        ) : (
          <ul
            aria-label={t("web.admin.settings.requests.preview.results")}
            className="flex list-none flex-col items-start gap-0.5 pt-2"
          >
            {results.map((result) => (
              <li key={result.tmdb_id}>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => {
                    setQuery(result.title);
                    setPicked(result);
                  }}
                >
                  {result.title}
                  {result.year ? (
                    <span className="text-muted-foreground">
                      {t("web.admin.settings.requests.preview.resultYear", {
                        year: result.year,
                      })}
                    </span>
                  ) : null}
                </Button>
              </li>
            ))}
          </ul>
        )
      ) : null}

      {picked
        ? children({
            title: picked,
            requesterUserId: requester === ANYONE ? undefined : Number(requester),
          })
        : null}
    </div>
  );
}
