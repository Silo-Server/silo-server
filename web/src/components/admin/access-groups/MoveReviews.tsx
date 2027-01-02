/* eslint-disable react-refresh/only-export-components -- the read and what shows it belong together. */
import { useQuery } from "@tanstack/react-query";

import {
  captureAdminUserAuthority,
  getAdminUser,
  previewAdminUserGroup,
} from "@/api/v2/adminUsers";
import type { LiveAccessReview } from "@/api/v2/liveAccessReview";
import { Skeleton } from "@/components/ui/skeleton";
import { useT } from "@/i18n";
import { LiveAccessReviewList } from "@/pages/admin-tv/liveAccess/LiveAccessReviewList";

/**
 * How many users' channels are read before a move. Each is a change the server
 * works out; past this the review of each user comes up as they are moved.
 */
const REVIEWED_USERS = 20;

/** What moving each user to a group does to live channels, by user. */
export function useMoveReviews(userIds: number[], groupId: number) {
  return useQuery({
    queryKey: ["admin", "accessGroups", "moveReviews", groupId, userIds],
    queryFn: async () => {
      const context = captureAdminUserAuthority();
      const reviews = new Map<number, LiveAccessReview>();
      // One after the other: the server works on one at a time.
      for (const id of userIds) {
        const review = await previewAdminUserGroup(await getAdminUser(id, context), groupId);
        if (review?.changes_access) reviews.set(id, review);
      }
      return reviews;
    },
    enabled: userIds.length > 0 && userIds.length <= REVIEWED_USERS,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  });
}

export function MoveReviews({ reviews }: { reviews: ReturnType<typeof useMoveReviews> }) {
  const t = useT();
  if (reviews.isLoading) return <Skeleton className="h-12 w-full" />;
  // Past the limit, or not read: each user's review comes up as they are moved.
  if (!reviews.data || reviews.data.size === 0) return null;
  return (
    <section className="space-y-2">
      <h3 className="font-medium">{t("web.admin.tv.liveAccess.profiles.editorTitle")}</h3>
      {[...reviews.data].map(([id, review]) => (
        <LiveAccessReviewList key={id} review={review} />
      ))}
    </section>
  );
}
