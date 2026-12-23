import {
  lazy,
  Suspense,
  useEffect,
  useRef,
  type ComponentType,
  type LazyExoticComponent,
} from "react";
import { Navigate, useParams, useSearchParams } from "react-router";

import {
  ADMIN_SETTINGS_NAV,
  adminSettingsHref,
  resolveAdminSettingsPageID,
} from "@/lib/adminSettingsSearch";
import { PageColumn } from "@/components/page/PageHeader";
import { RouteLoading } from "@/components/RouteLoading";
import { SettingsPageDescriptionContext } from "@/components/settings/settingsPageDescription";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { useT } from "@/i18n";
import { isRestorePending } from "@/lib/scrollRestoration";
import { ADMIN_SETTINGS_IMPORTS } from "./adminSettingsRoutes";
import "@/styles/admin-settings.css";

const SETTINGS_COMPONENTS: Record<string, LazyExoticComponent<ComponentType>> = Object.fromEntries(
  Object.entries(ADMIN_SETTINGS_IMPORTS).map(([id, load]) => [id, lazy(load)]),
);

function settingsComponent(id: string) {
  const component = SETTINGS_COMPONENTS[id];
  if (!component) {
    throw new Error(`Missing admin settings component for ${id}`);
  }
  return component;
}

// Fail at load, not on first visit, when a nav page has no component. The nav
// items themselves are read live: their label and description getters return
// text in the current language, so they must not be copied.
for (const item of ADMIN_SETTINGS_NAV) settingsComponent(item.id);

/**
 * Server settings pages. The admin sidebar lists each one under the topic it
 * belongs to; this only mounts the page the URL names. The bare
 * /admin/settings, where the old Settings entry led, opens the first page.
 */
export default function AdminSettingsLayout() {
  const t = useT();
  const params = useParams();
  const [searchParams] = useSearchParams();
  const activeContentRef = useRef<HTMLDivElement>(null);
  const rawPageId = params["*"]?.replace(/^\/+|\/+$/g, "") || null;
  const legacyTabId = searchParams.get("tab");
  const requestedId = rawPageId ?? legacyTabId;
  const activeId = resolveAdminSettingsPageID(requestedId);

  const active = activeId ? ADMIN_SETTINGS_NAV.find((item) => item.id === activeId) : undefined;
  const ActiveComponent = active ? SETTINGS_COMPONENTS[active.id] : undefined;

  useEffect(() => {
    if (!activeId) return;

    // Back or Forward returns to where the page was left instead.
    if (!isRestorePending()) window.scrollTo(0, 0);
    if (activeContentRef.current) {
      activeContentRef.current.scrollTop = 0;
    }
    activeContentRef.current?.focus({ preventScroll: true });
  }, [activeId]);

  // Old query-string tabs and retired page ids become canonical page URLs; an
  // unknown or missing id opens the first page.
  if (!active || !ActiveComponent) {
    const fallback = ADMIN_SETTINGS_NAV[0];
    return fallback ? <Navigate to={adminSettingsHref(fallback.id)} replace /> : null;
  }
  if (rawPageId !== activeId || legacyTabId !== null || searchParams.toString() !== "") {
    return <Navigate to={adminSettingsHref(active.id)} replace />;
  }

  return (
    <div className="w-full">
      {/* Settings pages stage their edits and only write them from the SaveBar,
          so leaving a page — the admin sidebar, browser back — would drop
          them. One guard for the whole area; the pages themselves only report
          that they are dirty. */}
      <UnsavedChangesGuard />
      <div
        ref={activeContentRef}
        role="region"
        aria-label={t("web.admin.settings.layout.regionLabel", { label: active.label })}
        tabIndex={-1}
        className="min-w-0 focus:outline-none"
      >
        <PageColumn width="settings">
          <SettingsPageDescriptionContext.Provider value={active.description}>
            <Suspense fallback={<RouteLoading />}>
              <ActiveComponent />
            </Suspense>
          </SettingsPageDescriptionContext.Provider>
        </PageColumn>
      </div>
    </div>
  );
}
