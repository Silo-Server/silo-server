import { ChevronLeft } from "lucide-react";
import { Link, useLocation, useNavigate, useSearchParams } from "react-router";
import { useT } from "@/i18n";
import { TOUCH_HIT_AREA } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { DeviceDetailPanel } from "./DeviceDetailPanel";

/** Set by the device list on its links: the query string it was showing. */
export interface DevicePageLinkState {
  from: string;
}

/** One device's page. `?profile=` opens that profile's settings. */
export function DevicePage({ userId, deviceId }: { userId: number; deviceId: string }) {
  const [searchParams] = useSearchParams();
  return (
    <div className="space-y-5">
      <BackToDevices />
      <DeviceDetailPanel
        userId={userId}
        deviceId={deviceId}
        initialProfileId={searchParams.get("profile")}
      />
    </div>
  );
}

/**
 * Returns to the list. Coming from it, this goes back in history rather than
 * opening it again, so the list keeps its filters and scroll position.
 */
function BackToDevices() {
  const t = useT();
  const navigate = useNavigate();
  const from = (useLocation().state as DevicePageLinkState | null)?.from;
  return (
    <Link
      to={`/admin/devices${from ?? ""}`}
      onClick={(event) => {
        if (from === undefined || event.metaKey || event.ctrlKey || event.shiftKey) return;
        event.preventDefault();
        void navigate(-1);
      }}
      className={cn(
        "text-muted-foreground hover:text-foreground -ms-1 inline-flex items-center gap-1 text-sm",
        TOUCH_HIT_AREA,
      )}
    >
      <ChevronLeft aria-hidden="true" className="size-4 rtl:rotate-180" />
      {t("web.admin.devices.detail.back")}
    </Link>
  );
}
