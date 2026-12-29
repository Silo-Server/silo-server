import { useCallback, useEffect, useState } from "react";
import { toast } from "sonner";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import type { RoomPickerResponse } from "@/api/v2/watchTogetherPicker";
import { useT } from "@/i18n";
import type { WatchTogetherRoomConnectionResult } from "@/player/hooks/useWatchTogetherRoomConnection";

interface Dismissal {
  type: "hide_personal" | "hide_together";
  content_id: string;
  key: string;
  progressAt?: string;
}

function hiddenIn(data: RoomPickerResponse, item: Dismissal) {
  if (item.type === "hide_personal") return (data.hidden_personal ?? []).includes(item.content_id);
  if (!data.shared_history) return null;
  return !data.shared_history.some(
    ({ item: card }) => (card.series_id ?? card.content_id) === item.key,
  );
}

// The shelf is keyed by room and viewer. Keep Undo intact when a write is
// refused, and reconcile an uncertain write before offering another one.
export function usePickerDismissals(
  write: WatchTogetherRoomConnectionResult["setPickerHidden"],
  connected: boolean,
  refresh: () => Promise<{ isSuccess: boolean; data?: RoomPickerResponse }>,
) {
  const t = useT();
  const [dismissals, setDismissals] = useState<Dismissal[]>([]);
  const [sending, setSending] = useState(false);
  const [check, setCheck] = useState<{
    item: Dismissal;
    hidden: boolean;
    owner: NonNullable<ReturnType<typeof captureProfileRequestContext>>;
  } | null>(null);
  const [failed, setFailed] = useState(false);

  const apply = useCallback(
    (item: Dismissal, hidden: boolean, saved: boolean) => {
      if (saved) {
        setDismissals((prev) => (hidden ? [...prev, item] : prev.filter((d) => d !== item)));
      } else {
        toast.error(t("web.watchTogether.actions.genericFailed"));
      }
    },
    [t],
  );

  useEffect(() => {
    if (!check || !connected || !isCapturedProfileAuthorityActive(check.owner)) return;
    let current = true;
    void refresh().then((fresh) => {
      if (!current) return;
      if (isCapturedProfileAuthorityActive(check.owner)) {
        if (!fresh.isSuccess || !fresh.data) {
          setFailed(true);
          return;
        }
        apply(check.item, check.hidden, hiddenIn(fresh.data, check.item) === check.hidden);
      }
      setFailed(false);
      setCheck(null);
    });
    return () => {
      current = false;
    };
  }, [apply, check, connected, refresh]);

  const saving = sending || !!check;
  async function dismiss(item: Dismissal, hidden: boolean) {
    const owner = captureProfileRequestContext();
    if (!owner || !write || saving) return;
    setSending(true);
    const saved = await write(item.type, item.content_id, hidden);
    setSending(false);
    if (!isCapturedProfileAuthorityActive(owner)) return;
    if (saved === null) {
      setCheck({ item, hidden, owner });
    } else {
      apply(item, hidden, saved);
      if (saved && !hidden) void refresh();
    }
  }

  function retry() {
    if (check) setCheck({ ...check });
    else void refresh();
  }
  return { dismissals, dismiss, saving, retry, failed };
}
