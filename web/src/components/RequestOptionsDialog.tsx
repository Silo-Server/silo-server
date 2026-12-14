import { Loader2 } from "lucide-react";
import { RequestOptionFields, SavedRequestOptions } from "@/components/RequestOptionFields";
import { RequestedVersion } from "./RequestVersion";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useRequestPicks, type useRequestOptionPrompt } from "@/hooks/useRequestOptionPrompt";
import { useServerText, useT } from "@/i18n";

export function RequestOptionsDialog({
  prompt,
  busy,
  close,
  approve,
}: ReturnType<typeof useRequestOptionPrompt> & { approve?: string }) {
  const t = useT();
  const text = useServerText();
  const { chosen, fields } = useRequestPicks(prompt?.offer, prompt?.stale, prompt?.chooseVersion);
  if (!prompt) return null;
  const waiting = prompt.offer.requester_reselection_required;
  const review = approve && (waiting || prompt.offer.review_required || prompt.stale);
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !busy) close();
      }}
    >
      <DialogContent className="sm:max-w-md" showCloseButton={!busy}>
        <DialogHeader>
          <DialogTitle className="wrap-anywhere">
            {prompt.edit
              ? text(
                  "web.requests.options.editTitle",
                  { title: prompt.title },
                  `Edit options for ${prompt.title}`,
                )
              : approve
                ? text(
                    "web.requests.options.review",
                    { title: prompt.title },
                    `Review ${prompt.title}`,
                  )
                : text(
                    "web.requests.options.request",
                    { title: prompt.title },
                    `Request ${prompt.title}`,
                  )}
          </DialogTitle>
          <DialogDescription>
            {approve
              ? text(
                  "web.requests.options.reviewHint",
                  undefined,
                  "Review the requested settings before approving.",
                )
              : text(
                  "web.requests.options.hint",
                  undefined,
                  "These settings apply to this request only.",
                )}
          </DialogDescription>
        </DialogHeader>
        <RequestedVersion request={prompt.offer} />
        <SavedRequestOptions choices={prompt.offer.saved} profiles={prompt.offer.profiles} />
        {review ? (
          <p role="alert" className="text-sm text-amber-600 dark:text-amber-400">
            {waiting
              ? text(
                  "web.requests.options.waiting",
                  undefined,
                  "The requester must choose new settings in My Requests before you can approve.",
                )
              : prompt.offer.review_required
                ? text(
                    "web.requests.options.reviewDefaults",
                    undefined,
                    "Some saved settings are no longer available. Review the current choices before approving. Locked settings will use the configured defaults.",
                  )
                : text(
                    "web.requests.options.reviewChanges",
                    undefined,
                    "This request changed. Review the latest settings before approving.",
                  )}
          </p>
        ) : null}
        <RequestOptionFields
          {...fields}
          stale={!review && fields.stale}
          disabled={busy || waiting}
        />
        <DialogFooter>
          <Button variant="outline" onClick={close} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button
            disabled={busy || chosen === null}
            onClick={() => {
              if (chosen !== null) void prompt.submit(chosen);
            }}
          >
            {busy ? <Loader2 className="size-4 animate-spin" aria-hidden="true" /> : null}
            {prompt.edit
              ? t("common.save")
              : (approve ??
                (fields.version?.version === "both"
                  ? text("web.requests.versions.requestBoth", undefined, "Request both versions")
                  : t("web.requests.request")))}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
