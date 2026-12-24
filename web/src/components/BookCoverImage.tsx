import { useState, type ComponentProps } from "react";

import { imageIdentity } from "@/hooks/useImageLoaded";
import { cn } from "@/lib/utils";

/** How far a cover's shape may be from its frame's before it is shown whole instead of cropped. */
const MAX_STRETCH = 1.25;

/**
 * A book's cover in an upright frame, or a square one. A cover of the other shape is shown whole,
 * over a blurred copy of itself. Fills its positioned parent, which clips it.
 */
export default function BookCoverImage({
  src,
  square = false,
  className,
  onLoad,
  ...props
}: Omit<ComponentProps<"img">, "src"> & { src: string; square?: boolean }) {
  const identity = imageIdentity(src);
  const [misfitIdentity, setMisfitIdentity] = useState("");
  const isMisfit = misfitIdentity === identity;
  return (
    <>
      {isMisfit ? (
        <img
          src={src}
          alt=""
          aria-hidden="true"
          className="absolute inset-0 h-full w-full scale-150 object-cover blur-lg brightness-[0.55]"
        />
      ) : null}
      <img
        {...props}
        src={src}
        className={cn(
          "relative h-full w-full",
          className,
          isMisfit ? "object-contain" : "object-cover",
        )}
        onLoad={(event) => {
          const { naturalWidth, naturalHeight } = event.currentTarget;
          const stretch = naturalWidth / naturalHeight / (square ? 1 : 2 / 3);
          if (stretch > MAX_STRETCH || stretch < 1 / MAX_STRETCH) setMisfitIdentity(identity);
          onLoad?.(event);
        }}
      />
    </>
  );
}
