import { useCallback, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import {
  profileSectionUpdatesQuery,
  useProfileSectionFlags,
  type ProfileSectionUpdates,
} from "@/hooks/queries/sections";
import { t } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import type { ProfileHomeRows } from "./useProfileHomeRows";

export type PendingSectionPage = NonNullable<ProfileSectionUpdates["pending"]>["pages"][number];

export interface SectionUpdates {
  /** Whether the server's changes reach this profile; undefined until known. */
  enabled: boolean | undefined;
  /** Still finding out whether this server has the switch. */
  checkingSupport: boolean;
  /** The state failed to load and none is known. */
  failed: boolean;
  /** A turn, or the look at what waits before turning on, is on its way. */
  busy: boolean;
  /** What turning on brings, while the user is asked about it. */
  confirming: PendingSectionPage[] | null;
  /** Off takes effect at once. On asks first when anything waits. */
  toggle(enabled: boolean): void;
  confirm(): void;
  cancel(): void;
  reload(): void;
}

function arrived(pages: readonly PendingSectionPage[]): string {
  const count = (kind: "new" | "changed" | "removed") =>
    pages.reduce((sum, page) => sum + page[kind].length, 0);
  const added = count("new");
  const changed = count("changed");
  const removed = count("removed");
  const parts = [
    ...(added ? [t("web.home.updates.newCount", { count: added })] : []),
    ...(changed ? [t("web.home.updates.changedCount", { count: changed })] : []),
    ...(removed ? [t("web.home.updates.removedCount", { count: removed })] : []),
  ];
  return parts.length > 0
    ? t("web.home.updates.onToastChanges", { changes: joinList(parts) })
    : t("web.home.updates.onToast");
}

/**
 * The "Get updates from the server" switch of Settings > Home Screen, for the
 * whole profile. The turn itself goes through the page's save queue, so it
 * never overtakes a change made before it. Null when the server has no switch.
 */
export function useSectionUpdates({
  setUpdates,
  updatesTarget,
  whenIdle,
}: Pick<ProfileHomeRows, "setUpdates" | "updatesTarget" | "whenIdle">): SectionUpdates | null {
  const queryClient = useQueryClient();
  const flags = useProfileSectionFlags();
  const supported = flags.data?.section_updates === true;
  const query = useQuery({ ...profileSectionUpdatesQuery(), enabled: supported });
  const [asking, setAsking] = useState<{
    pages: PendingSectionPage[];
    profile: NonNullable<ReturnType<typeof captureProfileRequestContext>>;
  } | null>(null);
  const [checking, setChecking] = useState(false);
  // A second click can beat the render that marks the switch busy.
  const checkingRef = useRef(false);

  const turnOn = useCallback(async () => {
    const profile = captureProfileRequestContext();
    if (!profile || checkingRef.current) return;
    checkingRef.current = true;
    setChecking(true);
    try {
      // A change still being saved may lock a row, which then isn't in the list.
      await whenIdle();
      const { enabled, pending } = await queryClient.fetchQuery({
        ...profileSectionUpdatesQuery(),
        staleTime: 0,
      });
      if (!isCapturedProfileAuthorityActive(profile)) return;
      const pages = pending?.pages ?? [];
      if (enabled || pages.length === 0) setUpdates(true, t("web.home.updates.onToast"));
      else setAsking({ pages, profile });
    } catch {
      if (isCapturedProfileAuthorityActive(profile)) toast.error(t("web.home.updates.checkFailed"));
    } finally {
      checkingRef.current = false;
      setChecking(false);
    }
  }, [queryClient, setUpdates, whenIdle]);

  if (!supported && !flags.isPending) return null;
  const confirming = asking && isCapturedProfileAuthorityActive(asking.profile) ? asking : null;
  return {
    enabled: updatesTarget ?? query.data?.enabled,
    checkingSupport: !supported,
    failed: query.isError && query.data === undefined,
    busy: checking || updatesTarget !== null,
    confirming: confirming?.pages ?? null,
    toggle: (enabled) => {
      if (enabled) void turnOn();
      else if (!checkingRef.current) setUpdates(false, t("web.home.updates.offToast"));
    },
    confirm: () => {
      if (confirming) setUpdates(true, arrived(confirming.pages));
      setAsking(null);
    },
    cancel: () => setAsking(null),
    reload: () => void query.refetch(),
  };
}
