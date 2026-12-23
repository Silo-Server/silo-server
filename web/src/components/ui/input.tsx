import * as React from "react";

import { cn } from "@/lib/utils";

function Input({ className, type, ...props }: React.ComponentProps<"input">) {
  return (
    <input
      type={type}
      data-slot="input"
      // min-h (one line plus the borders) grows the box when a browser minimum
      // font size makes the line taller than h-9, which rem doesn't follow.
      // A placeholder too long for the box (a search on a phone, in a longer
      // language) ends in an ellipsis instead of stopping mid-word. Only while
      // it shows: a typed value keeps the browser's plain clip.
      className={cn(
        "border-input bg-background selection:bg-primary selection:text-primary-foreground file:text-foreground placeholder:text-muted-foreground h-9 min-h-[calc(1lh+2px)] w-full min-w-0 rounded-md border px-3 py-1 text-base shadow-xs transition-[color,box-shadow] outline-none file:inline-flex file:h-7 file:border-0 file:bg-transparent file:text-sm file:font-medium placeholder-shown:text-ellipsis disabled:pointer-events-none disabled:cursor-not-allowed disabled:opacity-50 md:text-sm",
        "focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-[3px]",
        "aria-invalid:border-destructive aria-invalid:ring-destructive/20",
        className,
      )}
      {...props}
    />
  );
}

export { Input };
