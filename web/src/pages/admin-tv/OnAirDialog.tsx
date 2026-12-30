import type { AdminTvOnAirProgram } from "@/api/v2/adminTv";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { counted } from "./live/liveText";

/**
 * Asks what becomes of the program on air when a changed schedule is saved: it
 * plays to its end, or it is replaced now, which ends it for everyone watching.
 */
export function OnAirDialog({
  program,
  viewers,
  onClose,
  onSave,
}: {
  program: AdminTvOnAirProgram;
  /** How many are watching it. */
  viewers: number;
  onClose: () => void;
  onSave: (replace: boolean) => void;
}) {
  const t = useT();
  const { timeZone } = useTVTimeZone();
  return (
    <AlertDialog open onOpenChange={(open) => (open ? undefined : onClose())}>
      <AlertDialogContent className={TOUCH_TARGETS}>
        <AlertDialogHeader>
          <AlertDialogTitle>{t("web.admin.tv.builder.onAir.title")}</AlertDialogTitle>
          <AlertDialogDescription asChild>
            <div className="grid gap-3">
              <p>
                {t("web.admin.tv.builder.onAir.playing", {
                  title: program.title,
                  time: formatTime(Date.parse(program.end_at), { timeZone }),
                })}
              </p>
              <p className={viewers > 0 ? "text-destructive font-medium" : undefined}>
                {viewers > 0
                  ? t("web.admin.tv.builder.onAir.viewers", counted(viewers))
                  : t("web.admin.tv.builder.onAir.noViewers")}
              </p>
            </div>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter className="sm:flex-wrap">
          <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
          <AlertDialogAction variant="destructive" onClick={() => onSave(true)}>
            {t("web.admin.tv.builder.onAir.replace")}
          </AlertDialogAction>
          <AlertDialogAction onClick={() => onSave(false)}>
            {t("web.admin.tv.builder.onAir.keep")}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
