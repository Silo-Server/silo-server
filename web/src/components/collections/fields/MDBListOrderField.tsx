import { useT } from "@/i18n";
import type { MDBListFeedOrder } from "@/lib/collections/synced";

import { Segmented } from "./Segmented";

/**
 * Which order an MDBList list's titles come in: MDBList's ranking, or the
 * order its owner arranged by hand. MDBList doesn't say whether a list has
 * one, so the choice is always offered, ranking first.
 */
export function MDBListOrderField({
  value,
  onChange,
}: {
  value: MDBListFeedOrder;
  onChange: (order: MDBListFeedOrder) => void;
}) {
  const t = useT();
  return (
    <div className="grid gap-1.5">
      <Segmented
        label={t("web.collections.syncedList.listOrder")}
        value={value}
        options={[
          { value: "rank", label: t("web.collections.syncedList.listOrderRank") },
          { value: "custom", label: t("web.collections.syncedList.listOrderCustom") },
        ]}
        onChange={onChange}
      />
      <p className="text-muted-foreground text-xs">
        {t("web.collections.syncedList.listOrderHelp")}
      </p>
    </div>
  );
}
