// The size of a corner chip (⋯ menu, drag handle) over a collection poster.
// On a card with a drag handle (the poster container) that is too narrow for
// both chips side by side, both shrink to share the top edge with a 4 px gap,
// but never below a 24 px target. The insets come from CollectionPosterCard:
// 0.375 rem on cards this narrow, so each chip gets 50% - 0.5 rem.
export const POSTER_CHIP_SIZE =
  "size-8 max-lg:size-9 max-lg:@max-[5.5rem]/poster:size-[max(24px,calc(50cqw-0.5rem))] lg:@max-[5rem]/poster:size-[max(24px,calc(50cqw-0.5rem))]";
