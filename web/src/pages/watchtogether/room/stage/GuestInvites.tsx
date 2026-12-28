import { useId, useRef, useState } from "react";
import { Copy } from "lucide-react";
import type { WatchTogetherGuest } from "@/api/v2/watchTogetherGuests";
import { v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { QrCodeImage } from "@/components/QrCodeImage";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { useT } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";
import { formatDateTime } from "@/lib/datetime";
import { buildWatchTogetherInviteUrl, type WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { useGuestInvites } from "../../hooks/useGuestInvites";

/** A link just made. The server shows it once, so closing the dialog forgets it. */
interface NewLink {
  guestId: string;
  url: string;
  reusable: boolean;
  copied: boolean;
  madeAt: number;
}

/** Lets the host invite people without an account, and take their place away again. */
export function GuestInvites({
  room,
  open,
  onOpenChange,
}: {
  room: WatchTogetherRoomSnapshot;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const t = useT();
  const linkId = useId();
  useDateTimeFormat();
  const { list, create, end } = useGuestInvites(room, open);
  const [link, setLink] = useState<NewLink | null>(null);
  const [reusable, setReusable] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A second click can come before the button is drawn as disabled.
  const creating = useRef(false);
  // Counts closings, so an answer that arrives after one is dropped.
  const closings = useRef(0);
  const [removing, setRemoving] = useState<WatchTogetherGuest | null>(null);

  const guests = list.data?.items ?? [];
  const limit = list.data?.limit;
  const links = guests.filter((guest) => guest.state === "invited");
  // A link for anyone holds no place in the party.
  const places = guests.length - links.filter((item) => item.reusable).length;
  const full = limit !== undefined && places >= limit;
  const replaces = reusable && links.some((item) => item.reusable);
  // Used, cancelled or expired: a list asked for since the link was made no longer has it.
  // An older list says nothing, because it can predate the link.
  if (
    link &&
    list.data &&
    list.data.askedAt > link.madeAt &&
    !links.some((item) => item.id === link.guestId)
  ) {
    setLink(null);
  }

  async function copy(url: string) {
    const copied = await copyTextToClipboard(url).then(
      () => true,
      () => false,
    );
    setLink((current) => (current?.url === url ? { ...current, copied } : current));
  }

  function handleCreate() {
    if (creating.current) return;
    creating.current = true;
    setError(null);
    const opened = closings.current;
    create.mutate(reusable, {
      onSuccess: ({ guest, invite_path, madeAt }) => {
        if (closings.current !== opened) return;
        const url = buildWatchTogetherInviteUrl(invite_path);
        if (!url) return;
        setLink({ guestId: guest.id, url, reusable: guest.reusable, copied: false, madeAt });
        void copy(url);
      },
      onError: (cause) => {
        if (closings.current !== opened) return;
        setError(v2ErrorText(cause, t("web.watchTogether.guests.createFailed")));
      },
      onSettled: () => {
        creating.current = false;
      },
    });
  }

  function handleEnd(guest: WatchTogetherGuest) {
    if (end.isPending) return;
    setError(null);
    end.mutate(guest.id, {
      onSuccess: () => setLink((current) => (current?.guestId === guest.id ? null : current)),
      onError: (cause) => setError(v2ErrorText(cause, t("web.watchTogether.guests.endFailed"))),
      onSettled: () => setRemoving(null),
    });
  }

  function stateText(guest: WatchTogetherGuest) {
    if (guest.watching) return t("web.watchTogether.guests.watching");
    return guest.connected
      ? t("web.watchTogether.guests.connected")
      : t("web.watchTogether.guests.away");
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) {
          closings.current += 1;
          setLink(null);
          setError(null);
        }
        onOpenChange(next);
      }}
    >
      <DialogContent className="max-h-[90dvh] min-w-0 overflow-y-auto sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("web.watchTogether.guests.title")}</DialogTitle>
          <DialogDescription>{t("web.watchTogether.guests.help")}</DialogDescription>
        </DialogHeader>
        <p className="text-muted-foreground text-sm">{t("web.watchTogether.guests.slots")}</p>

        {link ? (
          <div className="space-y-3">
            <p role="status" className="text-sm font-medium">
              {link.copied
                ? t("web.watchTogether.guests.created")
                : t("web.watchTogether.guests.copyFailed")}
            </p>
            <div className="space-y-2">
              <div className="flex items-baseline justify-between gap-2">
                <Label htmlFor={linkId}>{t("web.watchTogether.guests.link")}</Label>
                <span id={`${linkId}-who`} className="text-muted-foreground text-xs">
                  {t(
                    link.reusable
                      ? "web.watchTogether.guests.anyone"
                      : "web.watchTogether.guests.onePerson",
                  )}
                </span>
              </div>
              <div className="flex gap-2">
                <Input
                  id={linkId}
                  aria-describedby={`${linkId}-who`}
                  dir="ltr"
                  readOnly
                  value={link.url}
                  onFocus={(event) => event.target.select()}
                />
                <Button type="button" variant="outline" onClick={() => void copy(link.url)}>
                  <Copy className="size-4" />
                  {t("web.watchTogether.guests.copy")}
                </Button>
              </div>
            </div>
            <QrCodeImage text={link.url} label={t("web.watchTogether.guests.qr")} />
          </div>
        ) : null}

        <div className="space-y-2">
          <RadioGroup
            aria-label={t("web.watchTogether.guests.who")}
            className="gap-2"
            value={reusable ? "anyone" : "one"}
            disabled={full || create.isPending}
            onValueChange={(value) => setReusable(value === "anyone")}
          >
            <RadioCardItem
              value="one"
              label={t("web.watchTogether.guests.onePerson")}
              hint={t("web.watchTogether.guests.onePersonHint")}
            />
            <RadioCardItem
              value="anyone"
              label={t("web.watchTogether.guests.anyone")}
              hint={t("web.watchTogether.guests.anyoneHint")}
            />
          </RadioGroup>
          {replaces ? (
            <p className="text-muted-foreground text-xs">
              {t("web.watchTogether.guests.replaces")}
            </p>
          ) : null}
          <Button
            type="button"
            className="w-full"
            variant={link ? "outline" : "default"}
            disabled={full || create.isPending}
            onClick={handleCreate}
          >
            {t("web.watchTogether.guests.create")}
          </Button>
          {full ? (
            <p className="text-muted-foreground text-xs">
              {t("web.watchTogether.guests.limit", { count: limit })}
            </p>
          ) : null}
          {error ? (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
        </div>

        {list.isError && !list.data ? (
          <div role="alert" className="flex items-center justify-between gap-2 text-sm">
            {t("web.watchTogether.guests.loadFailed")}
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={list.isFetching}
              onClick={() => void list.refetch()}
            >
              {t("common.tryAgain")}
            </Button>
          </div>
        ) : null}

        {guests.length > 0 ? (
          <ul aria-label={t("web.watchTogether.guests.list")} className="divide-border/60 divide-y">
            {guests.map((guest) => (
              <li key={guest.id} className="flex items-center gap-3 py-2.5">
                {guest.state === "invited" ? (
                  <span className="text-muted-foreground min-w-0 flex-1 text-sm">
                    {t(
                      guest.reusable
                        ? "web.watchTogether.guests.openLink"
                        : "web.watchTogether.guests.unused",
                      {
                        time: guest.expires_at
                          ? formatDateTime(guest.expires_at, { seconds: false })
                          : "",
                      },
                    )}
                  </span>
                ) : (
                  <div className="min-w-0 flex-1">
                    <div dir="auto" className="truncate text-sm font-medium">
                      {guest.display_name}
                    </div>
                    <div className="text-muted-foreground text-xs">{stateText(guest)}</div>
                  </div>
                )}
                {guest.state === "invited" ? (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={end.isPending}
                    onClick={() => handleEnd(guest)}
                  >
                    {t("web.watchTogether.guests.revoke")}
                  </Button>
                ) : (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={end.isPending}
                    aria-label={t("web.watchTogether.guests.removeLabel", {
                      name: guest.display_name ?? "",
                    })}
                    onClick={() => setRemoving(guest)}
                  >
                    {t("web.watchTogether.guests.remove")}
                  </Button>
                )}
              </li>
            ))}
          </ul>
        ) : null}

        <ConfirmDialog
          open={removing !== null}
          onOpenChange={(next) => {
            if (!next) setRemoving(null);
          }}
          title={t("web.watchTogether.guests.removeTitle", { name: removing?.display_name ?? "" })}
          description={t("web.watchTogether.guests.removeBody")}
          confirmLabel={t("web.watchTogether.guests.remove")}
          variant="destructive"
          isPending={end.isPending}
          onConfirm={() => {
            if (removing) handleEnd(removing);
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
