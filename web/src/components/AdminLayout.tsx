import { useEffect, useLayoutEffect, useMemo, useState } from "react";
import { Link, Outlet, useLocation } from "react-router";
import AdminSidebar from "@/components/AdminSidebar";
import { AdminSectionCommandDialog } from "@/components/AdminSectionCommandDialog";
import { LiveAccessReviewHost } from "@/pages/admin-tv/liveAccess/LiveAccessReviewHost";
import ServerActivity from "@/components/ServerActivity";
import { RestartBanner } from "@/components/admin/RestartBanner";
import { SetupBanner } from "@/components/admin/SetupBanner";
import { PageFrame } from "@/components/page/PageHeader";
import { ShellGlow } from "@/components/ShellGlow";
import { publishActivityButton } from "@/lib/activityButton";
import { RouteLoading } from "@/components/RouteLoading";
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetHeader,
  SheetTitle,
  SheetTrigger,
} from "@/components/ui/sheet";
import { AdminNavTopicsProvider } from "@/hooks/useAdminNavTopics";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useRevealSetting } from "@/hooks/useRevealSetting";
import { useAdminMessages, useT } from "@/i18n";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import { usePolicyCapability } from "@/hooks/queries/admin/policy";
import { useAdminServerStatus } from "@/hooks/queries/admin/settings";
import {
  TV_ADMIN_TOPIC,
  buildAdminCommandNavSections,
  isAdminNavItemActive,
} from "@/lib/adminNavigation";
import { resolveAdminDocumentTitle, resolveAdminHeaderTitle } from "@/lib/documentTitle";
import { SEARCH_SHORTCUT_LABEL } from "@/lib/keyboardShortcut";
import { Menu, Search, X } from "lucide-react";

const ADMIN_DESKTOP_MEDIA_QUERY = "(min-width: 64rem)";
/** The play-mark glyph on the phone header's logo tile; not text. */
const LOGO_GLYPH = "▶";

export default function AdminLayout() {
  return (
    <AdminNavTopicsProvider>
      <AdminShell />
    </AdminNavTopicsProvider>
  );
}

function AdminShell() {
  // Admin text is its own catalog chunk; show the route loading state until it has loaded.
  return useAdminMessages() ? <AdminLayoutContent /> : <RouteLoading />;
}

function AdminLayoutContent() {
  const t = useT();
  const [mobileOpen, setMobileOpen] = useState(false);
  const [commandOpen, setCommandOpen] = useState(false);
  const location = useLocation();
  const { data: adminInstallations } = useAdminPluginInstallations();
  const policyCapability = usePolicyCapability();
  // The one restart prompt for the admin area. Read here, not in a page: a
  // restart is owed by the server, not by the page that happened to ask for
  // it, so the prompt has to survive navigating away from settings. The query
  // is shared and cached, so the settings overview reading the same status
  // costs nothing extra.
  const { data: serverStatus } = useAdminServerStatus();
  // Mounted here rather than on the dashboard so Cmd+K reaches every admin
  // page, which is what the pages that advertise the shortcut assume.
  const adminSearchSections = useMemo(
    () =>
      buildAdminCommandNavSections(adminInstallations, {
        policyEditorAvailable: policyCapability.data?.editor_available === true,
      }),
    [adminInstallations, policyCapability.data?.editor_available],
  );
  const documentTitle = resolveAdminDocumentTitle(location.pathname);
  const isTv =
    location.pathname.startsWith("/admin/live/") || location.pathname === "/admin/settings/live-tv";
  const mobileTitle = isTv ? t("web.tv.title") : resolveAdminHeaderTitle(location.pathname);

  useDocumentTitle(documentTitle);
  useRevealSetting();

  // Publish this shell on the document root, as Layout does with
  // `data-app-shell`. Out-of-tree chrome (the audiobook MiniBar, which stays
  // mounted across admin navigation) sets its start edge from
  // `--app-sidebar-offset`, and app.css resolves that to this shell's fixed
  // 240px sidebar only while the attribute is present; otherwise the bar
  // would start at 0px and paint over the bottom of the admin navigation.
  useLayoutEffect(() => {
    const root = document.documentElement;
    root.dataset.adminShell = "true";
    return () => {
      delete root.dataset.adminShell;
    };
  }, []);

  useEffect(() => {
    const desktopMedia = window.matchMedia(ADMIN_DESKTOP_MEDIA_QUERY);
    const closeMobileNavigation = (event: MediaQueryListEvent) => {
      if (event.matches) {
        setMobileOpen(false);
      }
    };

    desktopMedia.addEventListener("change", closeMobileNavigation);
    return () => desktopMedia.removeEventListener("change", closeMobileNavigation);
  }, []);

  // `clip` rather than `hidden`: `hidden` makes this wrapper a scroll container
  // that never scrolls, so every `sticky` element on an admin page (the phone
  // header, a page's pinned panel) would stick to it and scroll away with the
  // page. `flow-root` keeps the phone header's top margin inside the wrapper,
  // as `hidden` did.
  return (
    <div className="bg-background relative flow-root min-h-[100dvh] overflow-x-clip">
      <AdminSectionCommandDialog
        sections={adminSearchSections}
        open={commandOpen}
        onOpenChange={setCommandOpen}
      />
      <LiveAccessReviewHost />
      <a
        href="#main-content"
        className="focus:bg-background focus:text-foreground focus:ring-ring sr-only focus:not-sr-only focus:fixed focus:start-4 focus:top-4 focus:z-50 focus:rounded-lg focus:px-4 focus:py-2 focus:text-sm focus:font-medium focus:ring-2 focus:outline-none"
      >
        {t("web.admin.shell.skipToContent")}
      </a>
      <ShellGlow className="from-primary/6" />
      {/* Desktop sidebar, with the admin search at its top */}
      <div className="hidden lg:block">
        <AdminSidebar onSearch={() => setCommandOpen(true)} />
      </div>

      <Sheet open={mobileOpen} onOpenChange={setMobileOpen}>
        {/* Mobile header. Pinned while the page scrolls, below the
            impersonation banner when one shows, so an in-page jump target
            needs `scroll-mt-24` below lg to land clear of it (the root's
            scroll padding adds the banner).
            The buttons grow with Text Size, so the title gets less of the row;
            under 16.75rem (a 320 px phone at Large or Extra large) the logo tile
            goes and the gap beside the menu button tightens to give it back.
            The row's gap keeps a cut-off title's "…" off the search button; the
            menu gap is that much smaller so the title loses no room to it. */}
        <div
          data-sticky-header
          className="glass-dark border-border/70 @container sticky top-(--impersonation-banner-height) z-30 mx-3 mt-3 flex items-center justify-between gap-1 rounded-2xl border px-3 py-2.5 lg:hidden"
        >
          <div className="flex min-w-0 items-center gap-1.5 @max-[16.75rem]:gap-1">
            <SheetTrigger asChild>
              <button
                className="text-muted-foreground hover:text-foreground hover:bg-accent/60 focus-visible:ring-ring/60 flex h-11 w-11 shrink-0 items-center justify-center rounded-xl transition-all focus-visible:ring-[3px] focus-visible:outline-none"
                aria-label={t("web.admin.shell.mobileHeader.openNavigation")}
              >
                <Menu className="h-5 w-5" />
              </button>
            </SheetTrigger>
            <div className="flex min-w-0 items-center gap-2">
              <div className="text-primary border-border/70 bg-surface flex h-9 w-9 shrink-0 items-center justify-center rounded-xl border text-sm font-bold @max-[16.75rem]:hidden">
                {LOGO_GLYPH}
              </div>
              <div className="min-w-0">
                {/* Not `truncate`: it cuts accents and descenders off this tight line box, and
                    stops CJK labels wrapping. A word too wide for the column ends in "…". */}
                <span className="text-muted-foreground block overflow-x-clip text-[0.625rem] leading-none font-semibold tracking-[0.16em] text-ellipsis uppercase">
                  {t("web.admin.shell.mobileHeader.eyebrow")}
                </span>
                {/* truncate clips to the line box: a tighter leading cuts off descenders and accents. */}
                <span className="block truncate text-[0.9375rem] leading-normal font-extrabold tracking-tight">
                  {mobileTitle}
                </span>
              </div>
            </div>
          </div>
          <div className="flex items-center gap-1">
            <AdminSearchButton onClick={() => setCommandOpen(true)} />
            <ServerActivity className="max-lg:h-11 max-lg:w-11" />
          </div>
        </div>

        {/* Mobile sidebar drawer */}
        <SheetContent
          side="left"
          showCloseButton={false}
          onCloseAutoFocus={(event) => {
            if (window.matchMedia(ADMIN_DESKTOP_MEDIA_QUERY).matches) {
              event.preventDefault();
              document.getElementById("main-content")?.focus({ preventScroll: true });
            }
          }}
          className="w-[320px] max-w-[calc(100vw-3rem)] gap-0 border-e-0 p-0 sm:max-w-[320px]"
        >
          <SheetHeader className="sr-only">
            <SheetTitle>{t("web.admin.shell.drawer.title")}</SheetTitle>
          </SheetHeader>
          <SheetClose asChild>
            <button
              type="button"
              aria-label={t("web.admin.shell.drawer.close")}
              className="text-muted-foreground hover:text-foreground hover:bg-accent focus-visible:ring-ring/60 absolute end-4 top-4 z-10 flex h-11 w-11 items-center justify-center rounded-xl transition-colors focus-visible:ring-[3px] focus-visible:outline-none"
            >
              <X className="h-5 w-5" aria-hidden="true" />
            </button>
          </SheetClose>
          <AdminSidebar embedded onNavigate={() => setMobileOpen(false)} />
        </SheetContent>
      </Sheet>

      {/* Desktop activity indicator; search lives in the sidebar. It sits
          below the impersonation banner, which would otherwise cover it. */}
      <div className="fixed end-5 top-[calc(1.25rem+var(--impersonation-banner-height))] z-40 hidden items-center gap-2 lg:flex">
        <ServerActivity onVisibleChange={publishActivityButton} />
      </div>

      {/* `lg:pt-14` starts the page title 3.5rem down, as on every other page,
          level with the end of the activity control (top-5 below any banner,
          h-9). PageHeader keeps its buttons clear of that control at the side.
          A side panel that sticks on desktop starts 4rem below any banner to
          stay under it. `--activity-inset` is how far this 1560px column
          ends from the window's edge.
          `--page-gutter` is published so fixed page chrome (the collection
          editor's save bar) can line up with the content column.
          `scroll-mt-24` keeps Skip to content's jump clear of the phone
          header. The bottom padding adds `--playback-bar-clearance`, the
          background playback bar's measured footprint (0 without one), at
          every width, so the end of each page scrolls clear of the bar. */}
      <main
        id="main-content"
        tabIndex={-1}
        className="relative z-10 min-h-screen min-w-0 scroll-mt-24 px-(--page-gutter) pt-4 pb-[calc(1rem+var(--playback-bar-clearance,0px))] [--activity-inset:max(var(--page-gutter),(100vw_-_1rem_-_var(--shell-sidebar)_-_1560px)_/_2)] [--page-gutter:1rem] [--shell-sidebar:240px] sm:[--page-gutter:1.5rem] lg:ms-[240px] lg:scroll-mt-0 lg:pt-14 lg:pb-[calc(2rem+var(--playback-bar-clearance,0px))] lg:[--page-gutter:2rem] xl:[--page-gutter:2.5rem]"
      >
        <PageFrame className="admin-shell">
          {/* Above the routed page and inside the content column, so every
              admin page carries the prompt and none of them can be covered by
              it. */}
          <SetupBanner />
          <RestartBanner
            restartRequired={serverStatus?.restart_required}
            restartSignal={serverStatus?.restart_mark_count}
          />
          {isTv && (
            <nav
              aria-label={t("web.tv.title")}
              className="border-border mb-4 flex overflow-x-auto border-b lg:hidden"
            >
              {TV_ADMIN_TOPIC.items.map((item) => {
                const { href, icon: Icon, label } = item;
                const active = isAdminNavItemActive(item, location.pathname);
                return (
                  <Link
                    key={href}
                    to={href}
                    aria-current={active ? "page" : undefined}
                    className="text-muted-foreground aria-[current=page]:text-foreground flex min-h-12 flex-1 flex-col items-center justify-center gap-1 border-b-2 border-transparent px-1 py-2 text-[0.6875rem] font-medium whitespace-nowrap aria-[current=page]:border-current sm:flex-row sm:gap-2 sm:text-sm"
                  >
                    <Icon aria-hidden="true" className="size-4" />
                    {label}
                  </Link>
                );
              })}
            </nav>
          )}
          <Outlet />
        </PageFrame>
      </main>
    </div>
  );
}

/** The phone header's search button; desktop has the field in the sidebar. */
function AdminSearchButton({ onClick }: { onClick: () => void }) {
  const t = useT();
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={t("web.admin.shell.search.label")}
      title={t("web.admin.shell.search.title", { shortcut: SEARCH_SHORTCUT_LABEL })}
      className="text-muted-foreground hover:text-foreground hover:bg-accent/60 focus-visible:ring-ring/60 border-border/70 bg-surface/70 flex h-11 w-11 items-center justify-center rounded-xl border transition-colors focus-visible:ring-[3px] focus-visible:outline-none"
    >
      <Search className="h-5 w-5" aria-hidden="true" />
    </button>
  );
}
