import { MutationObserver, QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import type { ItemDetail } from "@/api/types";
import { catalogKeys, sectionKeys } from "./keys";
import { removeItemFromHomeSectionCaches, updateCatalogItemDetail } from "./mediaSurfaceRefresh";
import { PERSONAL_STATE_WRITE_KEY } from "./personalStateWrites";

describe("updateCatalogItemDetail", () => {
  const settled = () => new Promise((resolve) => setTimeout(resolve, 0));
  const cacheInvalidatedDetail = async (queryClient: QueryClient, itemId: string) => {
    const key = catalogKeys.itemDetail(itemId);
    queryClient.setQueryData(key, { content_id: itemId, tagline: "old" });
    // Another device's metadata save, while no page shows the item.
    await queryClient.invalidateQueries({ queryKey: key, exact: true });
    return key;
  };
  const favorite = (detail: ItemDetail) => ({
    ...detail,
    user_state: { played: false, is_favorite: true, in_watchlist: false },
  });

  it("refetches an invalidated detail it patched once every pending write settles", async () => {
    const queryClient = new QueryClient();
    const invalidatedKey = await cacheInvalidatedDetail(queryClient, "item-1");
    const otherKey = catalogKeys.itemDetail("item-2");
    queryClient.setQueryData(otherKey, { content_id: "item-2", tagline: "old" });
    const start = (options: { mutationKey?: readonly unknown[]; onMutate?: () => void }) => {
      let land!: () => void;
      const done = new MutationObserver(queryClient, {
        ...options,
        mutationFn: () => new Promise<void>((resolve) => (land = resolve)),
      }).mutate();
      return async () => {
        land();
        await done;
        await settled();
      };
    };
    // Two overlapping toggles on item-1, as from its card and its page, one on
    // item-2, and an unrelated write that must not hold the refetch back.
    const toggle = (itemId: string) =>
      start({
        mutationKey: PERSONAL_STATE_WRITE_KEY,
        onMutate: () => updateCatalogItemDetail(queryClient, itemId, favorite),
      });
    const landFirst = toggle("item-1");
    const landSecond = toggle("item-1");
    const landOther = toggle("item-2");
    start({});
    await settled();

    // Nothing may read item-1 while a write to it is pending...
    expect(queryClient.getQueryData<ItemDetail>(invalidatedKey)?.user_state?.is_favorite).toBe(
      true,
    );
    expect(queryClient.getQueryState(invalidatedKey)?.isInvalidated).toBe(false);
    await landFirst();
    expect(queryClient.getQueryState(invalidatedKey)?.isInvalidated).toBe(false);

    // ...and once the last one lands, its detail refetches.
    await landSecond();
    await landOther();
    expect(queryClient.getQueryState(invalidatedKey)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(otherKey)?.isInvalidated).toBe(false);
  });
});

describe("removeItemFromHomeSectionCaches", () => {
  // Home reads stale rows a few at a time. One marked fresh before its turn
  // keeps its old cards.
  it("leaves rows that lose no card stale", async () => {
    const queryClient = new QueryClient();
    const row = (section_type: string) => ({
      section: { section_type, total_count: 1, items: [{ content_id: "movie-1" }] },
    });
    queryClient.setQueryData(sectionKeys.homeItems("resume"), row("continue_watching"));
    queryClient.setQueryData(sectionKeys.homeItems("recent"), row("recently_added"));
    await queryClient.invalidateQueries({ queryKey: sectionKeys.home() });

    removeItemFromHomeSectionCaches(queryClient, "movie-1", "continue_watching");

    expect(queryClient.getQueryData(sectionKeys.homeItems("resume"))).toMatchObject({
      section: { items: [] },
    });
    expect(queryClient.getQueryState(sectionKeys.homeItems("recent"))?.isInvalidated).toBe(true);
  });
});
