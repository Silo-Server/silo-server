import { useId } from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ChannelListPager } from "@/pages/admin-tv/ChannelListPager";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminTvCollections, useAdminTvGroupNames } from "@/hooks/queries/admin/tv";
import { useLiveTVAvailable, useTVCollections } from "@/hooks/queries/tv";
import { useTVGroups } from "@/hooks/queries/tvGroups";
import { useT } from "@/i18n";
import { onNowSourceOf, type OnNowSourceKind, withOnNowSource } from "@/lib/homeRows/onNowSource";
import type { Surface } from "@/lib/homeRows/types";

/**
 * The channels an On Now row shows (tv_on_now): the profile's favorites, one
 * TV collection or one group. A profile picks from what it is shown itself;
 * an administrator, for every profile, from every TV collection (a profile
 * that is not shown the one picked does not get the row) and the groups of
 * its own lineup. It says when live TV is off, and while a list loads, has
 * nothing or failed.
 */
export function OnNowSourcePicker({
  config,
  surface,
  onChange,
}: {
  config: Record<string, unknown>;
  surface: Surface;
  onChange: (config: Record<string, unknown>) => void;
}) {
  const t = useT();
  const pickId = useId();
  const source = onNowSourceOf(config);
  const live = useLiveTVAvailable();
  const admin = surface === "admin";
  const collection = source.source === "collection";
  const viewerCollections = useTVCollections({
    enabled: !admin && collection && live.available,
  });
  const adminCollections = useAdminTvCollections({ enabled: admin && collection });
  const group = source.source === "group";
  const viewerGroups = useTVGroups({ enabled: !admin && group && live.available });
  // An administrator picks from every source's groups, not the ones their own
  // profile is shown.
  const adminGroups = useAdminTvGroupNames({ enabled: admin && group });
  const collections = admin ? adminCollections : viewerCollections;
  const groups = admin ? adminGroups : viewerGroups;
  const list = collection ? collections : groups;
  const paged =
    admin &&
    group &&
    (adminGroups.typed !== "" ||
      adminGroups.searching ||
      adminGroups.page > 1 ||
      !!adminGroups.nextCursor);
  const next = adminGroups.nextCursor;
  const groupNames = admin
    ? (adminGroups.data ?? [])
    : (viewerGroups.data ?? []).map((group) => group.name);
  const options: { value: string; label: string }[] = collection
    ? (collections.data ?? []).map((c) => ({ value: c.id, label: c.name }))
    : groupNames.map((name) => ({ value: name, label: name }));
  const fetched = options.length;
  const picked = collection ? source.collection_id : source.group;
  // A saved choice the lists do not hold says so once they are read, rather
  // than an empty box; until then it says they are loading.
  if (picked && !options.some((option) => option.value === picked))
    options.push({
      value: picked,
      label: paged
        ? picked
        : list.isError
          ? t("web.home.rows.onNow.loadFailed")
          : list.isPending
            ? t("web.home.rows.onNow.loading")
            : t("web.home.rows.onNow.unavailable"),
    });
  const kinds: { value: OnNowSourceKind; label: string }[] = [
    { value: "favorites", label: t("web.home.rows.onNow.favorites") },
    { value: "collection", label: t("web.home.rows.onNow.collection") },
    { value: "group", label: t("web.home.rows.onNow.group") },
  ];
  // The admin lists answer while live TV is off; the viewer lists do not.
  const listed = admin || live.available;
  let state: string | null = null;
  if (!listed) state = live.isPending ? t("web.home.rows.onNow.loading") : null;
  else if (list.isPending) state = t("web.home.rows.onNow.loading");
  else if (list.isError) state = t("web.home.rows.onNow.loadFailed");
  else if (fetched === 0 && paged) state = t("web.ui.select.noMatches");
  else if (fetched === 0)
    state = collection ? t("web.home.rows.onNow.noCollections") : t("web.home.rows.onNow.noGroups");

  return (
    <fieldset className="grid gap-3">
      <legend className="mb-2 text-sm font-medium">{t("web.home.rows.onNow.source")}</legend>
      {!live.isPending && !live.available ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.home.rows.onNow.tvOff")}
        </p>
      ) : null}
      <RadioGroup
        value={source.source}
        onValueChange={(value) =>
          onChange(withOnNowSource(config, { source: value as OnNowSourceKind }))
        }
      >
        {kinds.map((kind) => (
          <RadioCardItem key={kind.value} value={kind.value} label={kind.label} />
        ))}
      </RadioGroup>
      {source.source === "favorites" ? null : (
        <div className="grid gap-1.5">
          <label htmlFor={pickId} className="text-sm font-medium">
            {collection
              ? t("web.home.rows.onNow.pickCollection")
              : t("web.home.rows.onNow.pickGroup")}
          </label>
          {paged ? (
            <div className="flex flex-wrap items-center gap-2">
              <Input
                type="search"
                className="min-w-40 flex-1"
                value={adminGroups.typed}
                maxLength={200}
                aria-label={t("web.ui.select.searchOptions")}
                placeholder={t("web.ui.select.searchPlaceholder")}
                onChange={(event) => adminGroups.search(event.target.value)}
              />
              {adminGroups.page > 1 || next ? (
                <ChannelListPager
                  label={t("web.home.rows.onNow.pickGroup")}
                  page={adminGroups.page}
                  settled={!adminGroups.isPending}
                  onPrevious={adminGroups.previous}
                  onNext={next && !adminGroups.isPending ? () => adminGroups.next(next) : undefined}
                />
              ) : null}
            </div>
          ) : null}
          <Select
            value={picked ?? ""}
            disabled={options.length === 0 || (paged && adminGroups.isPending)}
            onValueChange={(value) =>
              onChange(
                withOnNowSource(
                  config,
                  collection
                    ? { source: "collection", collection_id: value }
                    : { source: "group", group: value },
                ),
              )
            }
          >
            <SelectTrigger id={pickId} className="w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {options.map((option) => (
                <SelectItem key={option.value} value={option.value}>
                  {option.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {state ? (
            <div role="status" className="text-muted-foreground flex items-center gap-2 text-sm">
              <p>{state}</p>
              {list.isError ? (
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => void list.refetch()}
                >
                  {t("common.retry")}
                </Button>
              ) : null}
            </div>
          ) : null}
        </div>
      )}
    </fieldset>
  );
}
