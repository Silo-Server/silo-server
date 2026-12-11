import { useMemo, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Check, Copy, Download, Loader2 } from "lucide-react";

import { useT, type Translate } from "@/i18n";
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
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { copyTextToClipboard } from "@/lib/clipboard";
import {
  defaultServerAddress,
  isPrivateHost,
  parseURL,
  pinFor,
  type Connection,
} from "@/lib/addMacAddresses";
import {
  useCreateNodePairing,
  useNodePairing,
  useRevokeNodePairing,
  useServerConnectionsDocument,
  type CreatedNodePairing,
  type NodePairing,
} from "@/hooks/queries/admin/nodePairings";

const SILO_NODE_MAC_RELEASES_URL = "https://github.com/Silo-Server/silo-node-mac/releases/latest";

// Examples, not text: an address reads the same in every language.
const SERVER_ADDRESS_EXAMPLE = "http://192.168.1.10:8090";
const MAC_ADDRESS_EXAMPLE = "http://mac-mini.example:8100";

function failureText(t: Translate, failure: NodePairing["failure"]): string {
  switch (failure) {
    case "not_this_node":
      return t("web.admin.nodes.addMac.failure.notThisNode");
    case "address_taken":
      return t("web.admin.nodes.addMac.failure.addressTaken");
    case "address_not_allowed":
      return t("web.admin.nodes.addMac.failure.addressNotAllowed");
    case "no_videotoolbox":
      return t("web.admin.nodes.addMac.failure.noVideoToolbox");
    case "capabilities_unreadable":
      return t("web.admin.nodes.addMac.failure.capabilitiesUnreadable");
    default:
      return t("web.admin.nodes.addMac.failure.unreachable");
  }
}

function CopyBlock({ text, label }: { text: string; label: string }) {
  const t = useT();
  const [copied, setCopied] = useState(false);
  return (
    <div className="space-y-2">
      <pre className="bg-muted max-h-40 overflow-auto rounded-md border p-3 font-mono text-xs break-all whitespace-pre-wrap">
        {text}
      </pre>
      <Button
        type="button"
        size="sm"
        variant="secondary"
        aria-label={label}
        onClick={() => {
          void copyTextToClipboard(text).then(() => setCopied(true));
        }}
      >
        {copied ? <Check className="size-4" /> : <Copy className="size-4" />}
        {copied ? t("web.admin.nodes.addMac.copied") : t("web.admin.nodes.addMac.copy")}
      </Button>
    </div>
  );
}

function PairingStatus({ pairing, name }: { pairing: NodePairing | undefined; name: string }) {
  const t = useT();
  if (!pairing || pairing.state === "pending") {
    return (
      <p className="text-muted-foreground flex items-center gap-2 text-sm" role="status">
        <Loader2 className="size-4 animate-spin" /> {t("web.admin.nodes.addMac.status.waiting")}
      </p>
    );
  }
  switch (pairing.state) {
    case "redeemed":
      return (
        <p className="text-muted-foreground flex items-center gap-2 text-sm" role="status">
          <Loader2 className="size-4 animate-spin" /> {t("web.admin.nodes.addMac.status.checking")}
        </p>
      );
    case "confirmed":
      return (
        <p
          className="flex items-center gap-2 text-sm text-emerald-600 dark:text-emerald-400"
          role="status"
        >
          <Check className="size-4" /> {t("web.admin.nodes.addMac.status.confirmed", { name })}
        </p>
      );
    case "failed":
      return (
        <div className="space-y-1 text-sm" role="status">
          <p className="text-amber-600 dark:text-amber-400">{failureText(t, pairing.failure)}</p>
          <p className="text-muted-foreground">{t("web.admin.nodes.addMac.status.retrying")}</p>
        </div>
      );
    case "expired":
      return (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.nodes.addMac.status.expired")}
        </p>
      );
    default:
      return (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.nodes.addMac.status.revoked")}
        </p>
      );
  }
}

/**
 * Admin > Nodes > Add a Mac: choose how the server and the Mac reach each
 * other, create a one-time pairing, and show its Terminal command and the
 * same pairing as text for the Silo Node app until the Mac is added.
 */
export function AddMacDialog({
  open,
  onOpenChange,
  defaultGroup,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The group the node list shows, which the new node joins. */
  defaultGroup: string;
}) {
  const t = useT();
  const connections = useServerConnectionsDocument();
  const create = useCreateNodePairing();
  const revoke = useRevokeNodePairing();
  const [name, setName] = useState("Mac");
  const [connection, setConnection] = useState<Connection>("local");
  const [address, setAddress] = useState<string | null>(null);
  const [macAddress, setMacAddress] = useState("");
  const [created, setCreated] = useState<CreatedNodePairing | null>(null);
  // Counts closes, so a pairing created after the dialog closed never fills
  // it again.
  const session = useRef(0);
  const pairing = useNodePairing(created?.id ?? null);

  const origin = typeof window === "undefined" ? "" : window.location.origin;
  const serverAddress = address ?? defaultServerAddress(connection, connections.data, origin);
  const parsed = parseURL(serverAddress);
  const pin = pinFor(parsed, connection, connections.data);
  const publicAddress = parsed !== null && !isPrivateHost(parsed.hostname);
  const unencrypted = parsed !== null && parsed.protocol === "http:" && !pin;
  const macParsed = parseURL(macAddress);
  // Require the connections document: it carries the TLS pin a direct
  // address gets, and a pairing made without it, while it loads or after it
  // failed, would send the secret over plain HTTP.
  const canCreate =
    connections.isSuccess &&
    name.trim() !== "" &&
    parsed !== null &&
    (connection !== "custom" || macParsed !== null) &&
    !create.isPending;

  const close = (next: boolean) => {
    if (!next) {
      session.current += 1;
      setCreated(null);
      setAddress(null);
      setMacAddress("");
      create.reset();
      revoke.reset();
    }
    onOpenChange(next);
  };

  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!canCreate || !parsed) return;
    const current = session.current;
    create.create(
      {
        name: name.trim(),
        group: defaultGroup || undefined,
        core_url: parsed.toString().replace(/\/$/, ""),
        spki_sha256: pin,
        pinned_url:
          connection === "custom" && macParsed
            ? macParsed.toString().replace(/\/$/, "")
            : undefined,
      },
      (result) => {
        if (session.current === current) setCreated(result);
      },
    );
  };

  const state = pairing.data?.state;
  const open_ =
    state === undefined || state === "pending" || state === "redeemed" || state === "failed";

  const choices: { value: Connection; label: string; hint: string }[] = useMemo(
    () => [
      {
        value: "local",
        label: t("web.admin.nodes.addMac.connection.local"),
        hint: t("web.admin.nodes.addMac.connection.localHint"),
      },
      {
        value: "tailscale",
        label: t("web.admin.nodes.addMac.connection.tailscale"),
        hint: t("web.admin.nodes.addMac.connection.tailscaleHint"),
      },
      {
        value: "custom",
        label: t("web.admin.nodes.addMac.connection.custom"),
        hint: t("web.admin.nodes.addMac.connection.customHint"),
      },
    ],
    [t],
  );

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>{t("web.admin.nodes.addMac.title")}</DialogTitle>
          <DialogDescription>{t("web.admin.nodes.addMac.description")}</DialogDescription>
        </DialogHeader>
        {created === null ? (
          <form onSubmit={submit} className="space-y-4">
            <p className="text-muted-foreground text-sm">
              {t("web.admin.nodes.addMac.requirements")}
            </p>
            <div className="space-y-2">
              <Label htmlFor="add-mac-name">{t("web.admin.nodes.addMac.nameLabel")}</Label>
              <Input
                id="add-mac-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                maxLength={1024}
              />
            </div>
            <fieldset className="space-y-2">
              <legend className="text-sm font-medium">
                {t("web.admin.nodes.addMac.connectionLabel")}
              </legend>
              <RadioGroup
                value={connection}
                onValueChange={(value) => {
                  setConnection(value as Connection);
                  setAddress(null);
                }}
              >
                {choices.map((choice) => (
                  <label
                    key={choice.value}
                    className="flex cursor-pointer items-start gap-3 rounded-md border p-3"
                  >
                    <RadioGroupItem value={choice.value} className="mt-0.5" />
                    <span className="space-y-0.5">
                      <span className="block text-sm font-medium">{choice.label}</span>
                      <span className="text-muted-foreground block text-xs">{choice.hint}</span>
                    </span>
                  </label>
                ))}
              </RadioGroup>
            </fieldset>
            <div className="space-y-2">
              <Label htmlFor="add-mac-server">
                {t("web.admin.nodes.addMac.serverAddressLabel")}
              </Label>
              <Input
                id="add-mac-server"
                value={serverAddress}
                placeholder={SERVER_ADDRESS_EXAMPLE}
                onChange={(e) => setAddress(e.target.value)}
                inputMode="url"
                autoComplete="off"
              />
              {publicAddress ? (
                <p className="text-xs text-amber-600 dark:text-amber-400">
                  {t("web.admin.nodes.addMac.publicWarning")}
                </p>
              ) : null}
              {unencrypted ? (
                <p className="text-xs text-amber-600 dark:text-amber-400">
                  {t("web.admin.nodes.addMac.unencryptedWarning")}
                </p>
              ) : null}
            </div>
            {connection === "custom" ? (
              <div className="space-y-2">
                <Label htmlFor="add-mac-address">
                  {t("web.admin.nodes.addMac.macAddressLabel")}
                </Label>
                <Input
                  id="add-mac-address"
                  value={macAddress}
                  placeholder={MAC_ADDRESS_EXAMPLE}
                  onChange={(e) => setMacAddress(e.target.value)}
                  inputMode="url"
                  autoComplete="off"
                />
              </div>
            ) : null}
            {connections.isError ? (
              <div className="flex items-center justify-between gap-3" role="alert">
                <p className="text-destructive text-sm">
                  {t("web.admin.nodes.addMac.connectionsFailed")}
                </p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={connections.isFetching}
                  onClick={() => void connections.refetch()}
                >
                  {t("common.retry")}
                </Button>
              </div>
            ) : null}
            {create.error ? (
              <p className="text-destructive text-sm" role="alert">
                {create.error.message}
              </p>
            ) : null}
            <DialogFooter>
              <Button type="button" variant="ghost" onClick={() => close(false)}>
                {t("common.cancel")}
              </Button>
              <Button type="submit" disabled={!canCreate}>
                {create.isPending ? <Loader2 className="size-4 animate-spin" /> : null}
                {t("web.admin.nodes.addMac.create")}
              </Button>
            </DialogFooter>
          </form>
        ) : (
          <div className="space-y-4">
            <Tabs defaultValue="app">
              <TabsList>
                <TabsTrigger value="app">{t("web.admin.nodes.addMac.appTab")}</TabsTrigger>
                <TabsTrigger value="terminal">
                  {t("web.admin.nodes.addMac.terminalTab")}
                </TabsTrigger>
              </TabsList>
              <TabsContent value="app" className="space-y-3">
                <div className="space-y-2">
                  <p className="text-muted-foreground text-sm">
                    {t("web.admin.nodes.addMac.appHelp")}
                  </p>
                  <Button asChild size="sm" variant="outline">
                    <a href={SILO_NODE_MAC_RELEASES_URL} target="_blank" rel="noopener noreferrer">
                      <Download className="size-4" />
                      {t("web.admin.nodes.addMac.downloadApp")}
                    </a>
                  </Button>
                </div>
                <CopyBlock text={created.pairing_text} label={t("web.admin.nodes.addMac.copy")} />
              </TabsContent>
              <TabsContent value="terminal" className="space-y-2">
                <p className="text-muted-foreground text-sm">
                  {t("web.admin.nodes.addMac.terminalHelp")}
                </p>
                <CopyBlock text={created.command} label={t("web.admin.nodes.addMac.copy")} />
              </TabsContent>
            </Tabs>
            <PairingStatus pairing={pairing.data} name={created.name} />
            {revoke.error && open_ ? (
              <p className="text-destructive text-sm" role="alert">
                {revoke.error.message}
              </p>
            ) : null}
            <DialogFooter>
              {open_ ? (
                <Button
                  type="button"
                  variant="ghost"
                  disabled={revoke.isPending}
                  onClick={() => revoke.mutate(created.id)}
                >
                  {t("web.admin.nodes.addMac.cancelPairing")}
                </Button>
              ) : null}
              <Button type="button" onClick={() => close(false)}>
                {t("common.done")}
              </Button>
            </DialogFooter>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
