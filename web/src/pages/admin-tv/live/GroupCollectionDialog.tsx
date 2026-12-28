import { useId, useState, type FormEvent } from "react";

import { createAdminTvCollection, tvFieldErrors, type AdminTvCollection } from "@/api/v2/adminTv";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { tvCreateErrorText } from "../tvText";
import { useSingleFlight } from "../useGuardedEditor";

/**
 * Makes a TV collection of one group of a live source: one that keeps the
 * group in sync, so its channels stay the group's switched-on channels at
 * every refresh, or one that starts with them as channels of its own.
 */
export function GroupCollectionDialog({
  sourceId,
  group,
  onClose,
  onMade,
}: {
  sourceId: string;
  /** The group, as the source names it. */
  group: string;
  onClose: () => void;
  onMade: (collection: AdminTvCollection) => void;
}) {
  const t = useT();
  const [name, setName] = useState(group.trim().slice(0, 200));
  const [linked, setLinked] = useState(true);
  const making = useSingleFlight();
  const [opener] = useState(() =>
    document.activeElement instanceof HTMLElement ? document.activeElement : null,
  );
  const [error, setError] = useState("");
  const nameId = useId();
  const errorId = useId();
  const howId = useId();

  function submit(event: FormEvent) {
    event.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setError(t("web.admin.tv.collections.nameRequired"));
      document.getElementById(nameId)?.focus();
      return;
    }
    setError("");
    const ref = { source_id: sourceId, group };
    void making.run(async () => {
      try {
        onMade(
          await createAdminTvCollection({
            name: trimmed,
            // In sync, the group's channels follow by number after any added by hand.
            ...(linked
              ? { channel_order: "manual" as const, follows: ref }
              : { channel_order: "number" as const, from_group: ref }),
          }),
        );
      } catch (err) {
        setError(tvFieldErrors(err).name ?? tvCreateErrorText(t, err, "collection"));
      }
    });
  }

  const choices = [
    {
      value: true,
      label: t("web.admin.tv.live.groupCollection.link"),
      help: t("web.admin.tv.live.groupCollection.linkHelp"),
    },
    {
      value: false,
      label: t("web.admin.tv.live.groupCollection.copy"),
      help: t("web.admin.tv.live.groupCollection.copyHelp"),
    },
  ];

  return (
    <Dialog open onOpenChange={(open) => (open || making.running.current ? undefined : onClose())}>
      <DialogContent
        className={cn("sm:max-w-md", TOUCH_TARGETS)}
        // Opened from a plain button, not a dialog trigger: focus goes back
        // to what had it when the dialog was put up.
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          if (opener?.isConnected) opener.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle dir="auto">
            {t("web.admin.tv.live.groupCollection.title", { group })}
          </DialogTitle>
          <DialogDescription>
            {t("web.admin.tv.live.groupCollection.newChannels")}
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={submit} noValidate>
          <div className="space-y-1.5">
            <Label htmlFor={nameId}>{t("web.admin.tv.collections.field.name")}</Label>
            <Input
              id={nameId}
              value={name}
              maxLength={200}
              required
              autoFocus
              dir="auto"
              aria-invalid={error ? true : undefined}
              aria-describedby={error ? errorId : undefined}
              onChange={(event) => {
                setError("");
                setName(event.target.value);
              }}
            />
          </div>
          {error ? (
            <p id={errorId} role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
          <fieldset className="space-y-2">
            <legend className="text-sm font-medium">
              {t("web.admin.tv.live.groupCollection.how")}
            </legend>
            {choices.map((choice, index) => (
              <label key={String(choice.value)} className="flex items-start gap-2.5 text-sm">
                <input
                  type="radio"
                  name={howId}
                  className="accent-primary mt-0.5 size-4 shrink-0"
                  checked={linked === choice.value}
                  // Named by its label alone; the sentence under it is its description.
                  aria-labelledby={`${howId}-${index}-label`}
                  aria-describedby={`${howId}-${index}`}
                  onChange={() => setLinked(choice.value)}
                />
                <span className="min-w-0">
                  <span id={`${howId}-${index}-label`} className="font-medium">
                    {choice.label}
                  </span>
                  <span id={`${howId}-${index}`} className="text-muted-foreground block text-xs">
                    {choice.help}
                  </span>
                </span>
              </label>
            ))}
          </fieldset>
          <DialogFooter>
            <Button type="button" variant="outline" disabled={making.pending} onClick={onClose}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" disabled={making.pending}>
              {making.pending ? t("web.ui.saving") : t("web.admin.tv.live.groupCollection.submit")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
