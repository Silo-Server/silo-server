import { useId, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ChevronDown } from "lucide-react";

import type { AdminTvGrantedProfile } from "@/api/v2/adminTv";
import { v2 } from "@/api/v2/request";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { formatCount } from "@/lib/numberFormat";

import { grantKey, groupGrants, withGrants } from "./collectionGrants";

function ProfileBox({
  profile,
  checked,
  disabled,
  onChange,
}: {
  profile: AdminTvGrantedProfile;
  checked: boolean;
  disabled: boolean;
  onChange: (on: boolean) => void;
}) {
  const t = useT();
  return (
    <label className="hover:bg-surface-hover flex min-h-11 cursor-pointer items-center gap-3 rounded-lg px-2.5 py-1.5">
      <input
        type="checkbox"
        className="accent-primary size-4 shrink-0"
        checked={checked}
        disabled={disabled}
        onChange={(event) => onChange(event.target.checked)}
      />
      <span dir="auto" className="min-w-0 flex-1 truncate text-sm">
        {profile.profile_name}
      </span>
      {profile.is_child ? (
        <Badge variant="outline">{t("web.admin.tv.builder.grants.child")}</Badge>
      ) : null}
    </label>
  );
}

/** One account in the picker: its profiles are read when it is opened. */
function AccountProfiles({
  userId,
  userName,
  value,
  disabled,
  onChange,
}: {
  userId: number;
  userName: string;
  value: readonly AdminTvGrantedProfile[];
  disabled: boolean;
  onChange: (next: AdminTvGrantedProfile[]) => void;
}) {
  const t = useT();
  const id = useId();
  const [open, setOpen] = useState(false);
  const profiles = useQuery({
    queryKey: ["admin", "tv", "grantProfiles", userId],
    queryFn: async ({ signal }) =>
      (
        await v2("GET /api/v2/admin/users/{id}/profiles", { path: { id: String(userId) }, signal })
      ).items.map(
        (profile): AdminTvGrantedProfile => ({
          user_id: String(userId),
          user_name: userName,
          profile_id: profile.id,
          profile_name: profile.name,
          is_child: profile.is_child,
        }),
      ),
    enabled: open,
    staleTime: 60_000,
    retry: false,
  });
  const granted = new Set(value.map(grantKey));
  const mine = value.filter((profile) => profile.user_id === String(userId)).length;

  return (
    <li>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={`${id}-profiles`}
        className="hover:bg-surface-hover focus-visible:ring-ring/60 flex min-h-11 w-full items-center gap-2 px-3 py-2 text-start outline-none focus-visible:ring-2"
        onClick={() => setOpen(!open)}
      >
        <ChevronDown
          className={cn("size-4 shrink-0 transition-transform", open ? "" : "-rotate-90")}
          aria-hidden="true"
        />
        <span dir="auto" className="min-w-0 flex-1 truncate text-sm font-medium">
          {userName}
        </span>
        {mine > 0 ? (
          <span className="text-muted-foreground text-xs">
            {t("web.admin.tv.builder.grants.grantedCount", {
              count: mine,
              count_text: formatCount(mine),
            })}
          </span>
        ) : null}
      </button>
      <div id={`${id}-profiles`} hidden={!open} className="ps-7 pe-2 pb-2">
        {profiles.isError ? (
          <p role="alert" className="text-destructive py-2 text-xs">
            {t("web.admin.tv.builder.grants.profilesFailed")}
          </p>
        ) : !profiles.data ? (
          <p role="status" className="text-muted-foreground py-2 text-xs">
            {t("common.loading")}
          </p>
        ) : (
          <>
            {profiles.data.length > 1 ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={disabled}
                onClick={() => onChange(withGrants(value, profiles.data, true))}
              >
                {t("web.admin.tv.builder.grants.grantAll")}
              </Button>
            ) : null}
            {profiles.data.map((profile) => (
              <ProfileBox
                key={profile.profile_id}
                profile={profile}
                checked={granted.has(grantKey(profile))}
                disabled={disabled}
                onChange={(on) => onChange(withGrants(value, [profile], on))}
              />
            ))}
          </>
        )}
      </div>
    </li>
  );
}

/**
 * Who a TV collection is granted to, edited from the collection's side: the
 * profiles that hold it, by account, each unticked to revoke; and every
 * account, to open and tick more. A child profile is marked: a grant is how
 * a child comes to see any channel. Nothing is written until the page saves.
 */
export function CollectionGrantsPanel({
  value,
  onChange,
  loading,
  failed,
  onRetry,
  disabled,
  headingId,
}: {
  value: readonly AdminTvGrantedProfile[];
  onChange: (next: AdminTvGrantedProfile[]) => void;
  /** The grants are still being read: nothing is shown as granted yet. */
  loading: boolean;
  failed: boolean;
  onRetry: () => void;
  disabled: boolean;
  headingId: string;
}) {
  const t = useT();
  const users = useAdminUsers();
  const [search, setSearch] = useState("");
  const groups = groupGrants(value);
  const needle = search.trim().toLowerCase();
  const accounts = (users.data ?? []).filter(
    (user) =>
      !needle ||
      user.username.toLowerCase().includes(needle) ||
      user.email.toLowerCase().includes(needle),
  );

  return (
    <section aria-labelledby={headingId} className="grid content-start gap-4">
      <div>
        <h3 id={headingId} tabIndex={-1} className="text-sm font-semibold outline-none">
          {t("web.admin.tv.collections.granted.title", {
            count: value.length,
            count_text: formatCount(value.length),
          })}
        </h3>
        <p className="text-muted-foreground mt-1 text-[0.8125rem]">
          {t("web.admin.tv.collections.profileHelp")}
        </p>
      </div>
      {failed ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.builder.grants.loadFailed")}
          <Button type="button" variant="outline" size="sm" onClick={onRetry}>
            {t("common.retry")}
          </Button>
        </div>
      ) : loading ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("common.loading")}
        </p>
      ) : (
        <div className="grid gap-6 lg:grid-cols-2">
          <section
            aria-labelledby={`${headingId}-held`}
            className="grid min-w-0 content-start gap-2"
          >
            <h4 id={`${headingId}-held`} className="text-sm font-medium">
              {t("web.admin.tv.builder.grants.held")}
            </h4>
            {groups.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                {t("web.admin.tv.builder.grants.none")}
              </p>
            ) : (
              <ul className="grid gap-3">
                {groups.map((group) => (
                  <li key={group.userId} className="border-border rounded-xl border p-2">
                    <div className="flex items-center justify-between gap-2 px-2.5 py-1">
                      <span dir="auto" className="min-w-0 truncate text-sm font-semibold">
                        {group.userName ||
                          t("web.admin.tv.collections.granted.account", { id: group.userId })}
                      </span>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={disabled}
                        aria-label={t("web.admin.tv.builder.grants.revokeAllOf", {
                          name: group.userName,
                        })}
                        onClick={() => onChange(withGrants(value, group.profiles, false))}
                      >
                        {t("web.admin.tv.builder.grants.revokeAll")}
                      </Button>
                    </div>
                    {group.profiles.map((profile) => (
                      <ProfileBox
                        key={profile.profile_id}
                        profile={profile}
                        checked
                        disabled={disabled}
                        onChange={() => onChange(withGrants(value, [profile], false))}
                      />
                    ))}
                  </li>
                ))}
              </ul>
            )}
          </section>
          <section
            aria-labelledby={`${headingId}-all`}
            className="grid min-w-0 content-start gap-2"
          >
            <h4 id={`${headingId}-all`} className="text-sm font-medium">
              {t("web.admin.tv.builder.grants.accounts")}
            </h4>
            <Input
              type="search"
              autoComplete="off"
              value={search}
              aria-label={t("web.admin.tv.builder.grants.search")}
              placeholder={t("web.admin.tv.builder.grants.search")}
              onChange={(event) => setSearch(event.target.value)}
            />
            {users.isError ? (
              <p role="alert" className="text-destructive text-sm">
                {t("web.admin.tv.builder.grants.accountsFailed")}
              </p>
            ) : !users.data ? (
              <p role="status" className="text-muted-foreground text-sm">
                {t("common.loading")}
              </p>
            ) : accounts.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                {t("web.admin.tv.builder.grants.noAccounts")}
              </p>
            ) : (
              <ul className="border-border divide-border/60 max-h-96 divide-y overflow-y-auto rounded-xl border">
                {accounts.map((user) => (
                  <AccountProfiles
                    key={user.id}
                    userId={user.id}
                    userName={user.username}
                    value={value}
                    disabled={disabled}
                    onChange={onChange}
                  />
                ))}
              </ul>
            )}
          </section>
        </div>
      )}
    </section>
  );
}
