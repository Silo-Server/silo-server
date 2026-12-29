import { useAdminTvCollections, useAdminTvSources } from "@/hooks/queries/admin/tv";
import type {
  AdminTvAccessSubject,
  AdminTvAccessTarget,
  AdminTvAccessTargetKind,
} from "@/api/v2/adminTvAccess";
import { useT } from "@/i18n";
import { adminSettingsHref } from "@/lib/adminSettingsSearch";

/** Where the access mode is set. */
export const ACCESS_SETTINGS_PATH = adminSettingsHref("live-tv");

export const TARGET_KINDS: readonly AdminTvAccessTargetKind[] = [
  "all",
  "source",
  "source_group",
  "collection",
];

/** The names a target is shown with: its source's and its collection's. */
export interface TargetNames {
  source?: string;
  collection?: string;
}

/** What an allowance reaches, in words. */
export function useTargetText() {
  const t = useT();
  return (target: AdminTvAccessTarget, names: TargetNames = {}) => {
    const source = names.source || target.source_id || "";
    switch (target.kind) {
      case "all":
        return t("web.admin.tv.access.target.all");
      case "source":
        return t("web.admin.tv.access.target.source", { source });
      case "source_group":
        return t("web.admin.tv.access.target.group", { group: target.group ?? "", source });
      case "collection":
        return t("web.admin.tv.access.target.collection", {
          collection: names.collection || target.collection_id || "",
        });
    }
  };
}

/** Who holds an allowance, in words. */
export function useSubjectText() {
  const t = useT();
  return (subject: AdminTvAccessSubject) => {
    switch (subject.kind) {
      case "group":
        return t("web.admin.tv.access.subject.group", { name: subject.name });
      case "user":
        return t("web.admin.tv.access.subject.user", { name: subject.name });
      case "profile":
        return subject.child
          ? t("web.admin.tv.access.subject.childProfile", {
              name: subject.name,
              user: subject.user_name ?? "",
            })
          : t("web.admin.tv.access.subject.profile", {
              name: subject.name,
              user: subject.user_name ?? "",
            });
    }
  };
}

/**
 * Names a target by its source's and collection's names, read from the
 * bounded lists the server keeps of both; an answer that carries ids only
 * (the explanation, who can watch) is shown with names.
 */
export function useTargetNames(targets: readonly AdminTvAccessTarget[]) {
  const sources = useAdminTvSources({
    enabled: targets.some((target) => target.source_id),
    everyMs: false,
  });
  const collections = useAdminTvCollections({
    enabled: targets.some((target) => target.collection_id),
  });
  return {
    names: (target: AdminTvAccessTarget): TargetNames => ({
      source: sources.data?.find((s) => s.id === target.source_id)?.name,
      collection: collections.data?.find((c) => c.id === target.collection_id)?.name,
    }),
    /** Both lists are read (or failed: then targets show their ids). */
    ready: !sources.isLoading && !collections.isLoading,
  };
}
