import { createElement, type ReactNode } from "react";

import { useClampCut } from "@/hooks/useClampCut";
import { cn } from "@/lib/utils";

/**
 * Text that can be in either script, cut by a line clamp in `className`
 * (`line-clamp-2`, say). It takes its own direction, so English text cut on an
 * Arabic page keeps its start and ends in "…", and it carries `data-clamp-cut`
 * while the clamp cuts it, so Chrome shows that "…" too (app.css).
 *
 * `kind` says what the text is: "metadata" (a title or overview, `.bidi-text`)
 * or "name" (text someone typed, such as a name or a description,
 * `align-with-page`). Either way text that fits lines up with the page.
 * `children` follow the text inside the clamp, such as a machine-translation
 * label.
 */
export function ClampedText({
  as = "p",
  kind = "metadata",
  text,
  className,
  title,
  children,
}: {
  as?: "p" | "span" | "div" | "h1" | "h2" | "h3";
  kind?: "metadata" | "name";
  text: string;
  className?: string;
  title?: string;
  children?: ReactNode;
}) {
  const ref = useClampCut<HTMLElement>(text);
  return createElement(
    as,
    {
      ref,
      dir: "auto",
      title,
      className: cn(kind === "metadata" ? "bidi-text" : "align-with-page", className),
    },
    text,
    children,
  );
}
