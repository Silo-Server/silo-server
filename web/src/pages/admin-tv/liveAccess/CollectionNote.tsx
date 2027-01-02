import type { LiveAccessDraftCollection } from "@/api/v2/adminTvLiveAccess";
import { numberText, useT } from "@/i18n";

/** “Adds 4 of 7 · 1 waiting”: what of a collection a limited profile gets. */
export function CollectionNote({
  collection,
  ticked,
  profile,
}: {
  collection: LiveAccessDraftCollection;
  ticked: boolean;
  profile: { user: string; rating: string };
}) {
  const t = useT();
  const parts = [
    t(ticked ? "web.admin.tv.liveAccess.editor.accessTo" : "web.admin.tv.liveAccess.editor.adds", {
      // Adding it gives no channel the profile already has through its limit.
      ready_text: numberText(ticked ? collection.ready : collection.adds),
      total_text: numberText(collection.channels),
    }),
  ];
  const count = (n: number) => ({ count_text: numberText(n) });
  if (collection.waiting)
    parts.push(t("web.admin.tv.liveAccess.editor.waiting", count(collection.waiting)));
  if (collection.not_in_account)
    parts.push(
      t(
        collection.above_limit || collection.off || collection.waiting
          ? "web.admin.tv.liveAccess.editor.userMissing"
          : "web.admin.tv.liveAccess.editor.userMissingRest",
        { user: profile.user, ...count(collection.not_in_account) },
      ),
    );
  if (collection.above_limit)
    parts.push(
      t("web.admin.tv.liveAccess.editor.above", {
        rating: profile.rating,
        ...count(collection.above_limit),
      }),
    );
  if (collection.off) parts.push(t("web.admin.tv.liveAccess.editor.off", count(collection.off)));
  return parts.join(" · ");
}
