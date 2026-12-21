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
import { useT } from "@/i18n";

export function RequestOptionsDialog({
  prompt,
  busy,
  close,
  approve,
}: ReturnType<typeof useRequestOptionPrompt> & { approve?: string }) {
  const t = useT();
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
              ? t("web.requests.options.editTitle", { title: prompt.title })
              : approve
                ? t("web.requests.options.review", { title: prompt.title })
                : t("web.requests.options.request", { title: prompt.title })}
          </DialogTitle>
          <DialogDescription>
            {approve ? t("web.requests.options.reviewHint") : t("web.requests.options.hint")}
          </DialogDescription>
        </DialogHeader>
        <RequestedVersion request={prompt.offer} />
        <SavedRequestOptions choices={prompt.offer.saved} profiles={prompt.offer.profiles} />
        {review ? (
          <p role="alert" className="text-warning-label text-sm">
            {waiting
              ? t("web.requests.options.waiting")
              : prompt.offer.review_required
                ? t("web.requests.options.reviewDefaults")
                : t("web.requests.options.reviewChanges")}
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
                (fields.version && "version" in fields.version && fields.version.version === "both"
                  ? t("web.requests.versions.requestBoth")
                  : t("web.requests.request")))}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
