import { Home, List, Menu, Search } from "lucide-react";
import { SheetTrigger } from "@/components/ui/sheet";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useRootHeightProperty } from "@/hooks/useRootHeightProperty";
import { useT } from "@/i18n";
import { prefetchCatalog } from "@/pages/catalogRoute";
import { buildPersonalCatalogHref, buildQueryCatalogHref } from "@/pages/catalogSearchParams";

const actionClass =
  "text-muted-foreground hover:text-foreground active:bg-accent/60 focus-visible:ring-ring flex min-h-11 min-w-11 touch-manipulation flex-col items-center justify-center gap-1 rounded-xl focus-visible:ring-2 focus-visible:outline-none";

export function MobileActions({ compact, searching }: { compact: boolean; searching: boolean }) {
  const t = useT();
  return (
    <>
      <ViewTransitionLink
        to={buildQueryCatalogHref()}
        onPointerDown={prefetchCatalog}
        onFocus={prefetchCatalog}
        aria-label={t("web.shell.sidebar.search")}
        aria-current={searching ? "page" : undefined}
        className={actionClass}
      >
        <Search className="size-5" />
        {!compact && <span>{t("web.shell.sidebar.search")}</span>}
      </ViewTransitionLink>
      <SheetTrigger asChild>
        <button type="button" aria-label={t("web.shell.layout.openMenu")} className={actionClass}>
          <Menu className="size-5" />
          {!compact && <span>{t("web.shell.layout.openMenu")}</span>}
        </button>
      </SheetTrigger>
    </>
  );
}

export function MobileNavigation({ home, source }: { home: boolean; source?: string }) {
  const t = useT();
  const ref = useRootHeightProperty("--mobile-navigation-height");
  return (
    <nav
      ref={ref}
      aria-label={t("web.shell.sidebar.mainNavigation")}
      className="mobile-navigation border-border/70 bg-background/95 fixed inset-x-0 bottom-0 z-40 grid border-t text-[0.6875rem] leading-tight font-semibold backdrop-blur-xl lg:hidden"
    >
      <ViewTransitionLink to="/" aria-current={home ? "page" : undefined} className={actionClass}>
        <Home className="size-5" />
        <span>{t("web.shell.sidebar.home")}</span>
      </ViewTransitionLink>
      <ViewTransitionLink
        to={buildPersonalCatalogHref("watchlist")}
        aria-current={source === "watchlist" ? "page" : undefined}
        className={actionClass}
      >
        <List className="size-5" />
        <span>{t("web.shell.sidebar.watchlist")}</span>
      </ViewTransitionLink>
      <MobileActions compact={false} searching={source === "query"} />
    </nav>
  );
}
