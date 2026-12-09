import { Link } from "react-router";
import { ChevronDown, ChevronRight } from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { useEffect, useId, useRef, type MouseEvent, type ReactNode } from "react";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { motionScrollBehavior } from "@/hooks/usePrefersReducedMotion";
import { useIntentPrefetch } from "@/hooks/useIntentPrefetch";

// Shared building blocks for the grouped vertical navigation rails used by the
// admin sidebar and the user settings sidebar. Keeping the markup here means
// active states, spacing, and section headers stay consistent across both.

const NO_INTENT = () => Promise.resolve();

/**
 * Runs `onIntent` when the pointer settles on, or a press lands on, a link to
 * `href` (`useIntentPrefetch`), so Save-Data and 2G skip the speculative part.
 */
function useNavIntent(href: string | undefined, onIntent: (() => Promise<unknown>) | undefined) {
  return useIntentPrefetch(href && onIntent ? href : null, onIntent ?? NO_INTENT, "intent");
}

interface SideNavSectionProps {
  label: string;
  /** Stable id of the section, unique within the nav; the label is translated. */
  id: string;
  /** Prefix for the section heading id, e.g. "admin-nav". */
  idPrefix: string;
  children: ReactNode;
}

export function SideNavSection({ label, id, idPrefix, children }: SideNavSectionProps) {
  const headingId = `${idPrefix}-${id}`;
  return (
    <div role="group" aria-labelledby={headingId}>
      <h3
        id={headingId}
        className="text-muted-foreground mb-2 px-2 text-[0.625rem] font-semibold tracking-[0.18em] uppercase"
      >
        {label}
      </h3>
      <ul className="list-none space-y-0.5">{children}</ul>
    </div>
  );
}

interface SideNavItemProps {
  label: string;
  icon: LucideIcon;
  active?: boolean;
  badge?: ReactNode;
  /** Internal route rendered as a react-router <Link>. */
  href?: string;
  /**
   * With href, render a plain <a> (full page navigation) instead of a
   * react-router <Link>. Used for plugin routes mounted at /api/v2/plugin-content/plugins/...
   */
  external?: boolean;
  /** Without href, the item renders as a <button>. */
  onClick?: (event: MouseEvent<HTMLElement>) => void;
  /** The reader is likely to open this, so warm what it needs (see `useNavIntent`). */
  onIntent?: () => Promise<unknown>;
}

export function SideNavItem({
  label,
  icon: Icon,
  active = false,
  badge,
  href,
  external,
  onClick,
  onIntent,
}: SideNavItemProps) {
  const intent = useNavIntent(href, onIntent);
  const className = cn(
    "relative flex w-full items-center gap-2.5 rounded-xl px-3 py-2.5 text-start text-[0.8125rem] font-medium transition-colors duration-150",
    active
      ? "text-primary bg-accent"
      : "text-muted-foreground hover:text-foreground hover:bg-accent/70",
  );
  const inner = (
    <>
      {active && (
        <span
          className="absolute start-[-12px] top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
          style={{ background: "var(--primary)" }}
        />
      )}
      <span className="flex w-[18px] flex-shrink-0 items-center justify-center">
        <Icon className="h-[18px] w-[18px]" />
      </span>
      {/* Wraps so a badge that grows with the text size moves under the label
          instead of splitting the label or itself across lines. Beside the
          label the badge sits at the row's end; alone on its line it starts
          under the label. The flex wrapper keeps the badge one box, so text
          too long even for its own line wraps inside the pill; the tighter
          leading keeps a one-line badge within the label's line height. */}
      <span className="flex min-w-0 flex-1 flex-wrap items-center justify-between gap-x-2.5 gap-y-1">
        <span className="line-clamp-2 min-w-0 break-words">{label}</span>
        {badge && <span className="flex max-w-full leading-tight wrap-anywhere">{badge}</span>}
      </span>
    </>
  );
  const ariaCurrent = active ? "page" : undefined;

  return (
    <li>
      {href ? (
        external ? (
          <a href={href} onClick={onClick} aria-current={ariaCurrent} className={className}>
            {inner}
          </a>
        ) : (
          <Link
            to={href}
            onClick={onClick}
            {...intent}
            aria-current={ariaCurrent}
            className={className}
          >
            {inner}
          </Link>
        )
      ) : (
        <button type="button" onClick={onClick} aria-current={ariaCurrent} className={className}>
          {inner}
        </button>
      )}
    </li>
  );
}

interface SideNavTopicProps {
  label: string;
  icon: LucideIcon;
  open: boolean;
  onToggle: () => void;
  /** Shown on the heading while it is closed, standing in for its pages' own. */
  badge?: ReactNode;
  /** `SideNavSubItem`s. */
  children: ReactNode;
}

/**
 * A heading that opens to list a topic's pages. It never navigates: a click
 * only opens or closes it, so reaching a page is always the page's own row.
 */
/** Scroll an element just far enough to show it, without motion when asked. */
function revealInNav(element: HTMLElement | null) {
  // jsdom has no scrollIntoView.
  element?.scrollIntoView?.({ block: "nearest", behavior: motionScrollBehavior() });
}

export function SideNavTopic({
  label,
  icon: Icon,
  open,
  onToggle,
  badge,
  children,
}: SideNavTopicProps) {
  const listId = useId();
  const topicRef = useRef<HTMLLIElement>(null);
  const wasOpen = useRef(open);
  const Chevron = open ? ChevronDown : ChevronRight;

  // A topic opened near the bottom of the sidebar would list its pages below
  // the fold, and the click would seem to do nothing.
  useEffect(() => {
    if (open && !wasOpen.current) revealInNav(topicRef.current);
    wasOpen.current = open;
  }, [open]);

  return (
    <li ref={topicRef}>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={listId}
        onClick={onToggle}
        className={cn(
          "hover:text-foreground hover:bg-accent/70 flex w-full items-center gap-2.5 rounded-xl px-3 py-2.5 text-start text-[0.8125rem] font-medium transition-colors duration-150",
          open ? "text-foreground" : "text-muted-foreground",
        )}
      >
        <span className="flex w-[18px] flex-shrink-0 items-center justify-center">
          <Icon className="h-[18px] w-[18px]" />
        </span>
        <span className="line-clamp-2 min-w-0 break-words">{label}</span>
        <span className="ms-auto flex items-center gap-2">
          {!open && badge ? badge : null}
          <Chevron className="text-muted-foreground h-3.5 w-3.5" aria-hidden="true" />
        </span>
      </button>
      {open ? (
        <ul
          id={listId}
          aria-label={label}
          className="border-border/70 ms-[21px] mt-0.5 mb-1.5 list-none space-y-px border-s ps-3"
        >
          {children}
        </ul>
      ) : null}
    </li>
  );
}

interface SideNavSubItemProps {
  label: string;
  href: string;
  active?: boolean;
  badge?: ReactNode;
  /** See `SideNavItem`. */
  external?: boolean;
  onClick?: (event: MouseEvent<HTMLElement>) => void;
  /** See `SideNavItem`. */
  onIntent?: () => Promise<unknown>;
}

/** One page under a `SideNavTopic`: no icon, indented under its heading. */
export function SideNavSubItem({
  label,
  href,
  active = false,
  badge,
  external,
  onClick,
  onIntent,
}: SideNavSubItemProps) {
  const intent = useNavIntent(href, onIntent);
  const className = cn(
    "relative flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-start text-[0.78125rem] transition-colors duration-150",
    active
      ? "text-primary bg-accent font-medium"
      : "text-muted-foreground hover:text-foreground hover:bg-accent/70",
  );
  const inner = (
    <>
      {active && (
        <span
          className="absolute start-[-13px] top-1/2 h-4 w-[2px] -translate-y-1/2 rounded-full"
          style={{ background: "var(--primary)" }}
        />
      )}
      <span className="line-clamp-2 min-w-0 break-words">{label}</span>
      {badge && <span className="ms-auto">{badge}</span>}
    </>
  );
  const ariaCurrent = active ? "page" : undefined;
  const itemRef = useRef<HTMLLIElement>(null);

  // A deep link can open on a page far down the sidebar; keep it in sight.
  useEffect(() => {
    if (active) revealInNav(itemRef.current);
  }, [active]);

  return (
    <li ref={itemRef}>
      {external ? (
        <a href={href} onClick={onClick} aria-current={ariaCurrent} className={className}>
          {inner}
        </a>
      ) : (
        <Link
          to={href}
          onClick={onClick}
          {...intent}
          aria-current={ariaCurrent}
          className={className}
        >
          {inner}
        </Link>
      )}
    </li>
  );
}

/** A nav badge for a page holding something broken; the label is for screen readers. */
export function SideNavAttentionDot({ label }: { label: string }) {
  const t = useT();
  return (
    <span className="flex items-center">
      <span aria-hidden="true" className="block h-2 w-2 rounded-full bg-amber-400" />
      <span className="sr-only">{t("web.shell.sideNav.attention", { label })}</span>
    </span>
  );
}
