import { useEffect, useRef, useState, type FormEvent } from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useT } from "@/i18n";

import { counted } from "./live/liveText";

const MAX_NUMBER = 99_999_999;

/**
 * Over the channel list while a place is picked for channels: which they are,
 * and a number to put them at. The other way is a row of the list itself.
 */
export function PlacingBar({
  count,
  name,
  onNumber,
  onCancel,
}: {
  count: number;
  /** The channel's name, when it is one. */
  name?: string;
  onNumber: (number: number) => void;
  onCancel: () => void;
}) {
  const t = useT();
  const [typed, setTyped] = useState("");
  const bar = useRef<HTMLDivElement>(null);
  const field = useRef<HTMLInputElement>(null);
  // The button that started this is gone. A mouse and keyboard go on with the
  // number; on a touch screen that would bring the keyboard up over the list.
  useEffect(() => {
    const target = window.matchMedia?.("(pointer: fine)").matches ? field : bar;
    target.current?.focus();
  }, []);
  const number = /^\d{1,8}$/.test(typed.trim()) ? Number(typed.trim()) : 0;
  function submit(event: FormEvent) {
    event.preventDefault();
    if (number > 0) onNumber(number);
  }
  const heading = name
    ? t("web.admin.tv.channels.arrange.movingOne", { name })
    : t("web.admin.tv.channels.arrange.moving", counted(count));
  return (
    <div
      ref={bar}
      role="group"
      aria-label={heading}
      tabIndex={-1}
      // Under the admin's own header, which stays on top on a narrow screen.
      className="border-primary/40 bg-card/95 sticky top-[calc(var(--impersonation-banner-height)+4.75rem)] z-20 flex flex-wrap items-center gap-x-4 gap-y-3 rounded-2xl border px-4 py-3 shadow-lg backdrop-blur outline-none lg:top-(--impersonation-banner-height)"
      onKeyDown={(event) => {
        if (event.key === "Escape") onCancel();
      }}
    >
      <div className="min-w-0 flex-1 sm:min-w-48">
        <p dir="auto" className="truncate text-sm font-semibold">
          {heading}
        </p>
        <p className="text-muted-foreground text-xs">{t("web.admin.tv.channels.arrange.pick")}</p>
      </div>
      <form
        className="order-last flex items-center gap-2 sm:order-none"
        onSubmit={submit}
        noValidate
      >
        <label className="flex items-center gap-2 text-sm whitespace-nowrap">
          {t("web.admin.tv.channels.arrange.atNumber")}
          <Input
            ref={field}
            type="number"
            inputMode="numeric"
            min={1}
            max={MAX_NUMBER}
            step={1}
            className="w-24"
            value={typed}
            onChange={(event) => setTyped(event.target.value)}
          />
        </label>
        <Button type="submit" variant="outline" disabled={number === 0}>
          {t("web.admin.tv.channels.arrange.show")}
        </Button>
      </form>
      <Button type="button" variant="ghost" onClick={onCancel}>
        {t("common.cancel")}
      </Button>
    </div>
  );
}
