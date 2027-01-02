import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { useLocation } from "react-router";

import { setLiveAccessReviewer, type LiveAccessReview } from "@/api/v2/liveAccessReview";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { LiveAccessReviewList } from "./LiveAccessReviewList";

/**
 * Shows the review of any save on an admin page that changes who has which live
 * channels, such as deleting an access group, and answers the request that
 * waits for it. Mounted once, in the admin layout.
 */
export function LiveAccessReviewHost() {
  const t = useT();
  const [asked, setAsked] = useState<{ review: LiveAccessReview; changed: boolean } | null>(null);
  const answer = useRef<((save: boolean) => void) | null>(null);
  const title = useRef<HTMLHeadingElement>(null);
  // Leaving the page that saves is a no, also before its review has come.
  const { key } = useLocation();
  const page = useRef(key);
  useLayoutEffect(() => {
    page.current = key;
    return () => {
      answer.current?.(false);
      answer.current = null;
      setAsked(null);
    };
  }, [key]);

  useEffect(() => {
    const stop = setLiveAccessReviewer(
      (review, changed) =>
        new Promise((resolve) => {
          // One at a time: a second save that has to be reviewed is not made.
          if (answer.current) {
            resolve(false);
            return;
          }
          answer.current = resolve;
          setAsked({ review, changed });
        }),
      () => t("web.admin.tv.liveAccess.review.declined"),
      () => page.current,
    );
    return () => {
      stop();
      answer.current?.(false);
      answer.current = null;
    };
  }, [t]);

  const close = (save: boolean) => {
    const resolve = answer.current;
    answer.current = null;
    setAsked(null);
    resolve?.(save);
  };

  return (
    <Dialog open={asked !== null} onOpenChange={(open) => !open && close(false)}>
      {asked ? (
        <DialogContent
          className={cn("sm:max-w-xl", TOUCH_TARGETS)}
          aria-describedby={undefined}
          onOpenAutoFocus={(event) => {
            event.preventDefault();
            title.current?.focus();
          }}
        >
          <DialogHeader>
            <DialogTitle ref={title} tabIndex={-1} className="outline-none">
              {t("web.admin.tv.liveAccess.review.title")}
            </DialogTitle>
          </DialogHeader>
          {asked.changed ? (
            <p role="status" className="text-sm">
              {t("web.admin.tv.liveAccess.review.changed")}
            </p>
          ) : null}
          <LiveAccessReviewList review={asked.review} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => close(false)}>
              {t("common.cancel")}
            </Button>
            <Button type="button" onClick={() => close(true)}>
              {t("web.admin.tv.liveAccess.editor.save")}
            </Button>
          </DialogFooter>
        </DialogContent>
      ) : null}
    </Dialog>
  );
}
