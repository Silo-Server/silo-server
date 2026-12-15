import { ChevronRight } from "lucide-react";

import type { ItemDetail } from "@/api/types";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useT } from "@/i18n";

export interface BreadcrumbSegment {
  label: string;
  href?: string;
  /** The type of the item `href` opens, so warming it includes that type's view. */
  itemType?: ItemDetail["type"];
}

interface DetailBreadcrumbProps {
  segments: BreadcrumbSegment[];
}

export default function DetailBreadcrumb({ segments }: DetailBreadcrumbProps) {
  const t = useT();
  if (segments.length === 0) return null;

  return (
    <nav aria-label={t("web.detail.breadcrumb.label")}>
      <div className="flex items-center gap-1.5">
        {segments.map((segment, i) => {
          const isLast = i === segments.length - 1;
          return (
            <span key={i} className="flex items-center gap-1.5">
              {i > 0 && <ChevronRight className="text-muted-foreground/40 size-4" />}
              {segment.href && !isLast ? (
                // Every crumb is an ancestor of this page, so the motion should
                // read as going up rather than as another descent.
                <ViewTransitionLink
                  to={segment.href}
                  itemType={segment.itemType}
                  up
                  replace
                  dir="auto"
                  className="bidi-text text-foreground/90 hover:text-foreground text-[0.8125rem] transition-colors"
                >
                  {segment.label}
                </ViewTransitionLink>
              ) : (
                <span
                  className="text-foreground/80 text-[0.8125rem]"
                  {...(isLast ? { "aria-current": "page" as const } : {})}
                >
                  {segment.label}
                </span>
              )}
            </span>
          );
        })}
      </div>
    </nav>
  );
}
