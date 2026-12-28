import { keepPreviousData, useMutation, useQuery } from "@tanstack/react-query";
import { createGuestInvite, endGuest, listGuests } from "@/api/v2/watchTogetherGuests";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { memberKey } from "../room/members";

const REFRESH_MS = 30_000;

/** The guests and links of a party this profile hosts, current while `open`. */
export function useGuestInvites(room: WatchTogetherRoomSnapshot, open: boolean) {
  const roomId = room.room_id;
  // Someone who comes or goes changes the key, which reads the list again.
  const seated = (room.members ?? [])
    .filter((member) => member.is_guest)
    .map(memberKey)
    .join();
  const list = useQuery({
    queryKey: ["watch-party", "guests", roomId, seated],
    queryFn: async () => {
      const askedAt = performance.now();
      return { ...(await listGuests(roomId)), askedAt };
    },
    placeholderData: keepPreviousData,
    enabled: open,
    staleTime: 0,
    refetchInterval: REFRESH_MS,
  });

  // A refusal is news too: the limit was reached or someone left meanwhile.
  const onSettled = () => void list.refetch();
  const create = useMutation({
    mutationFn: async (reusable: boolean) => ({
      ...(await createGuestInvite(roomId, reusable)),
      madeAt: performance.now(),
    }),
    onSettled,
  });
  const end = useMutation({
    mutationFn: (guestId: string) => endGuest(roomId, guestId),
    onSettled,
  });
  return { list, create, end };
}
