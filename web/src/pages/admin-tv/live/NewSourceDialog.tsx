import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Loader2 } from "lucide-react";
import { Link } from "react-router";

import { TV_SOURCE_LIMITS_MOST, tvFieldErrors, tvSourceLimit } from "@/api/v2/adminTv";
import {
  createAdminTvGuideSource,
  createAdminTvSource,
  discoverAdminTvTuners,
  lookupAdminTvAddress,
  refreshAdminTvSource,
  testAdminTvSourceDraft,
  type AdminTvSourceTest,
  type AdminTvSourceTestResult,
} from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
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
import { useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { TvFieldError } from "../tvPresentation";
import { useSingleFlight } from "../useGuardedEditor";
import { AddressField } from "./AddressField";
import {
  addressBody,
  addressProblem,
  emptyAddress,
  sourceOfFile,
  streamLimitOf,
  type AddressProblem,
} from "./liveLogic";
import { adminTvLiveKeys, useAdminTvGuideSources, useAdminTvSources } from "./liveQueries";
import { ADDRESS_FIELD, addressRefusal, counted } from "./liveText";
import { TestResult } from "./RefreshPanel";
import type { AnySource } from "./sourceHealth";

export type NewSourceKind = "tuner" | "playlist" | "guide";

/** The kinds of channel source to choose from; a guide source has a dialog of its own. */
const KINDS = ["tuner", "playlist"] as const;

/** The server holds as many sources as its settings allow. */
interface SourceLimitRefusal {
  limit: "live" | "guide";
  /** The limit as the settings have it; undefined when they could not be read. */
  most?: number;
  /** What the server said. */
  text: string;
}

/** Says which limit was reached, and links to where it is raised, if it can be. */
function SourceLimitText({ refusal: { limit, most, text } }: { refusal: SourceLimitRefusal }) {
  const t = useT();
  // A tab of its own: what is typed here is not added yet.
  const link = (chunks: ReactNode) => (
    <Link
      className="text-foreground underline"
      to="/admin/settings/live-tv"
      target="_blank"
      rel="noreferrer"
    >
      {chunks}
    </Link>
  );
  if (most === undefined)
    return (
      <>
        {text} {link(t("web.admin.tv.live.steps.on.settings"))}
      </>
    );
  if (most >= TV_SOURCE_LIMITS_MOST[limit])
    return t(
      limit === "guide"
        ? "web.admin.tv.live.new.limit.guidesMost"
        : "web.admin.tv.live.new.limit.sourcesMost",
      counted(most),
    );
  return t(
    limit === "guide"
      ? "web.admin.tv.live.new.limit.guides"
      : "web.admin.tv.live.new.limit.sources",
    { ...counted(most), link },
  );
}

/** How long typing rests before an address is looked up. */
const LOOKUP_WAIT_MS = 400;

/**
 * The id of the source read from `url` already, once typing rests. Only the
 * server can tell: a stored address is never sent to a page. The address may
 * hold an account's password, so it is kept in no query key. A lookup that
 * fails says nothing; the source can be added all the same.
 */
function useSourceAt(of: "source" | "guide", url: string): string | undefined {
  const asked = url && `${of} ${url}`;
  const [answer, setAnswer] = useState<{ asked: string; id?: string }>({ asked: "" });
  useEffect(() => {
    if (!url) return;
    const abort = new AbortController();
    const timer = setTimeout(() => {
      lookupAdminTvAddress(of, url, abort.signal).then(
        (id) => abort.signal.aborted || setAnswer({ asked: `${of} ${url}`, id }),
        () => undefined,
      );
    }, LOOKUP_WAIT_MS);
    return () => {
      clearTimeout(timer);
      abort.abort();
    };
  }, [of, url]);
  return asked && answer.asked === asked ? answer.id : undefined;
}

/**
 * Adds a tuner, a playlist source or a guide source. Everything is on one
 * screen: what it is, its name, where it is read from. A channel source can be
 * tried before it is stored. What is added is on from the start; the channels
 * of a source start off. A guide is offered once a source was added, so that
 * its channels can be picked by whether they have listings.
 */
export function NewSourceDialog({
  initialKind,
  onClose,
  onCreated,
}: {
  initialKind: NewSourceKind;
  onClose: () => void;
  onCreated: (kind: NewSourceKind, id: string) => void;
}) {
  const t = useT();
  const [kind, setKind] = useState<NewSourceKind>(initialKind);
  // The source added, while a guide is offered after it.
  const [added, setAdded] = useState<{ kind: NewSourceKind; id: string; name: string } | null>(
    null,
  );
  const [name, setName] = useState("");
  const [nameError, setNameError] = useState(false);
  const [address, setAddress] = useState(() => emptyAddress("url"));
  const [problem, setProblem] = useState<AddressProblem | null>(null);
  // A tuner found on the network, or "manual" for one named by its address.
  const [device, setDevice] = useState<string>("");
  const [limit, setLimit] = useState("1");
  const [limitError, setLimitError] = useState(false);
  const [tested, setTested] = useState<AdminTvSourceTestResult | null>(null);
  const [error, setError] = useState<string | SourceLimitRefusal>("");
  const [refusals, setRefusals] = useState<Record<string, string>>({});
  const work = useSingleFlight();
  const [working, setWorking] = useState<"test" | "create" | null>(null);
  const kindName = useId();
  const deviceName = useId();
  const nameId = useId();
  const addressId = useId();
  const limitId = useId();
  const selectedKind = useRef<HTMLInputElement>(null);
  const content = useRef<HTMLDivElement>(null);
  // The button that was pressed is gone with the first step: the dialog itself
  // takes the focus, so its new title is read and Tab starts at its top.
  useEffect(() => {
    if (added) content.current?.focus();
  }, [added]);

  const tuners = useQuery({
    queryKey: adminTvLiveKeys.discoveredTuners(),
    queryFn: () => discoverAdminTvTuners(),
    enabled: kind === "tuner",
    staleTime: 0,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const found = tuners.data ?? [];
  const manual = kind === "tuner" && device === "manual";
  const needsAddress = kind !== "tuner" || manual;

  const settings = useAdminTvSettings();
  const sources = useAdminTvSources().data ?? [];
  const guides = useAdminTvGuideSources().data ?? [];
  const existing: readonly AnySource[] =
    kind === "guide" ? guides : sources.filter((source) => source.kind === kind);
  const lookedUp = useSourceAt(
    kind === "guide" ? "guide" : "source",
    needsAddress && address.mode === "url" && !addressProblem(address) ? address.value.trim() : "",
  );
  const again = needsAddress
    ? (sourceOfFile(address, existing) ??
      (kind === "guide" ? guides : sources).find((source: AnySource) => source.id === lookedUp))
    : undefined;
  const leave = () => (added ? onCreated(added.kind, added.id) : onClose());

  function reset(next: Partial<{ kind: NewSourceKind }>) {
    setTested(null);
    setError("");
    setRefusals({});
    setProblem(null);
    if (next.kind) {
      setKind(next.kind);
      setAddress(emptyAddress("url"));
      setDevice("");
    }
  }

  /** The source as the form has it, or null after saying what is missing. */
  function draft(forCreate: boolean): AdminTvSourceTest | null {
    const wrong = needsAddress ? addressProblem(address) : null;
    setProblem(wrong);
    const missingName = forCreate && !name.trim();
    setNameError(missingName);
    const badLimit = kind === "playlist" && streamLimitOf(limit) === null;
    setLimitError(badLimit);
    if (kind === "tuner" && !device) {
      setError(t("web.admin.tv.live.new.pickTuner"));
      return null;
    }
    if (missingName) {
      document.getElementById(nameId)?.focus();
      return null;
    }
    if (wrong) {
      document.getElementById(addressId)?.focus();
      return null;
    }
    if (badLimit) {
      document.getElementById(limitId)?.focus();
      return null;
    }
    if (kind === "tuner")
      return {
        kind,
        tuner: manual ? { base_url: address.value.trim() } : { device_id: device },
      };
    return { kind: "playlist", playlist: addressBody(address) };
  }

  const fail = async (err: unknown) => {
    const text = readableErrorText(err, t("web.admin.tv.common.actionFailed"));
    const limit = tvSourceLimit(err);
    if (limit) {
      // Read again: the limit may have been changed since the page was opened.
      const now = await settings.refetch();
      const value = now.isSuccess ? now.data.value : undefined;
      setError({
        limit,
        most: limit === "guide" ? value?.max_guide_sources : value?.max_live_sources,
        text,
      });
    } else setError(text);
    setRefusals(tvFieldErrors(err));
  };

  const test = () =>
    work.run(async () => {
      setError("");
      setRefusals({});
      setTested(null);
      const body = draft(false);
      if (!body) return;
      setWorking("test");
      try {
        setTested(await testAdminTvSourceDraft(body));
      } catch (err) {
        await fail(err);
      } finally {
        setWorking(null);
      }
    });

  function submit(event: FormEvent) {
    event.preventDefault();
    void work.run(async () => {
      setError("");
      setRefusals({});
      const body = draft(true);
      if (!body) return;
      setWorking("create");
      try {
        if (kind === "guide") {
          const created = await createAdminTvGuideSource({
            name: name.trim(),
            enabled: true,
            ...addressBody(address),
          });
          if (added) onCreated(added.kind, added.id);
          else onCreated(kind, created.id);
        } else {
          const created = await createAdminTvSource({
            ...body,
            name: name.trim(),
            // On from the start: its channels are what an administrator picks, and they start off.
            enabled: true,
            ...(kind === "playlist" ? { stream_limit: streamLimitOf(limit) ?? 1 } : {}),
          });
          // Its channels load while a guide is offered; its page follows the same refresh.
          void refreshAdminTvSource(created.id).catch(() => undefined);
          setAdded({ kind, id: created.id, name: created.name });
          reset({ kind: "guide" });
        }
      } catch (err) {
        await fail(err);
      } finally {
        setWorking(null);
      }
    });
  }

  // A found tuner is refused at its id (it has gone away since it was found):
  // that is said under the list it was picked from, not at an address field
  // the form does not show for it.
  const refusedAddress = addressRefusal(t, refusals, address.value, kind);
  const tunerRefusal = needsAddress ? undefined : refusedAddress;
  const kindText = {
    tuner: ["web.admin.tv.live.new.kind.tuner", "web.admin.tv.live.new.kind.tunerHelp"],
    playlist: ["web.admin.tv.live.new.kind.playlist", "web.admin.tv.live.new.kind.playlistHelp"],
  } as const;

  return (
    <Dialog open onOpenChange={(open) => (open || work.running.current ? undefined : leave())}>
      <DialogContent
        ref={content}
        className={cn("max-h-[90dvh] overflow-y-auto sm:max-w-2xl", TOUCH_TARGETS)}
        // Focus starts on the kind that is selected: on the first one, a key
        // press would switch kinds and start a search of the network.
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          if (selectedKind.current) selectedKind.current.focus();
          else document.getElementById(nameId)?.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle>
            {t(
              added
                ? "web.admin.tv.live.steps.guide.title"
                : kind === "guide"
                  ? "web.admin.tv.live.sources.addGuide"
                  : "web.admin.tv.live.new.title",
            )}
          </DialogTitle>
          <DialogDescription>
            {added
              ? t("web.admin.tv.live.new.guideStep.body", { name: added.name })
              : t(
                  kind === "guide"
                    ? "web.admin.tv.live.sources.guideSourcesHelp"
                    : "web.admin.tv.setup.importHint",
                )}
          </DialogDescription>
        </DialogHeader>
        <form className="min-w-0 space-y-5" onSubmit={submit} noValidate>
          {kind !== "guide" && (
            <fieldset disabled={work.pending} className="min-w-0 space-y-2">
              <legend className="text-sm leading-none font-medium">
                {t("web.admin.tv.live.new.kind.legend")}
              </legend>
              <div className="grid gap-2 sm:grid-cols-2">
                {KINDS.map((option) => (
                  <label
                    key={option}
                    className={cn(
                      "border-border has-focus-visible:ring-ring/60 grid cursor-pointer content-start gap-1 rounded-xl border p-3.5 has-focus-visible:ring-2",
                      kind === option ? "border-foreground bg-accent" : "hover:bg-surface-hover",
                    )}
                  >
                    <input
                      type="radio"
                      name={kindName}
                      className="sr-only"
                      ref={kind === option ? selectedKind : undefined}
                      checked={kind === option}
                      onChange={() => reset({ kind: option })}
                    />
                    <span className="text-sm font-semibold">{t(kindText[option][0])}</span>
                    <span className="text-muted-foreground text-[0.8125rem] leading-snug">
                      {t(kindText[option][1])}
                    </span>
                  </label>
                ))}
              </div>
            </fieldset>
          )}

          <fieldset disabled={work.pending} className="min-w-0 space-y-5">
            {kind === "tuner" ? (
              <fieldset className="min-w-0 space-y-2">
                <legend className="text-sm leading-none font-medium">
                  {t("web.admin.tv.live.new.tuners.legend")}
                </legend>
                {tuners.isFetching ? (
                  <p
                    role="status"
                    className="text-muted-foreground flex items-center gap-2 text-sm"
                  >
                    <Loader2 className="size-4 animate-spin" aria-hidden="true" />
                    {t("web.admin.tv.live.new.tuners.looking")}
                  </p>
                ) : tuners.isError ? (
                  <p role="alert" className="text-destructive text-sm">
                    {readableErrorText(tuners.error, t("web.admin.tv.common.actionFailed"))}
                  </p>
                ) : found.length === 0 ? (
                  <p role="status" className="text-muted-foreground text-sm">
                    {t("web.admin.tv.live.new.tuners.none")}
                  </p>
                ) : null}
                <div className="grid gap-2">
                  {found.map((tuner) => (
                    <label
                      key={tuner.device_id}
                      className={cn(
                        "border-border flex items-start gap-2.5 rounded-lg border p-3 text-sm",
                        tuner.source_id ? "opacity-60" : "cursor-pointer",
                      )}
                    >
                      <input
                        type="radio"
                        name={deviceName}
                        className="accent-primary mt-0.5 size-4 shrink-0"
                        disabled={Boolean(tuner.source_id)}
                        checked={device === tuner.device_id}
                        onChange={() => {
                          reset({});
                          setDevice(tuner.device_id);
                          if (!name.trim()) setName(tuner.model ?? "");
                        }}
                      />
                      <span className="min-w-0">
                        <span className="font-medium">
                          {tuner.model ?? t("web.admin.tv.live.new.tuners.unnamed")}
                        </span>
                        <span className="text-muted-foreground flex flex-wrap gap-x-2 text-xs">
                          <span>
                            {t("web.admin.tv.live.new.tuners.facts", {
                              ...counted(tuner.tuner_count),
                              id: tuner.device_id,
                            })}
                          </span>
                          {tuner.source_id ? (
                            <span>{t("web.admin.tv.live.new.tuners.added")}</span>
                          ) : null}
                        </span>
                      </span>
                    </label>
                  ))}
                  <label className="border-border flex cursor-pointer items-start gap-2.5 rounded-lg border p-3 text-sm">
                    <input
                      type="radio"
                      name={deviceName}
                      className="accent-primary mt-0.5 size-4 shrink-0"
                      checked={manual}
                      onChange={() => {
                        reset({});
                        setDevice("manual");
                      }}
                    />
                    <span className="font-medium">{t("web.admin.tv.live.new.tuners.manual")}</span>
                  </label>
                </div>
                <TvFieldError id={`${deviceName}-error`}>{tunerRefusal}</TvFieldError>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={tuners.isFetching}
                  onClick={() => void tuners.refetch()}
                >
                  {t("web.admin.tv.live.new.tuners.again")}
                </Button>
              </fieldset>
            ) : null}

            <div className="space-y-1.5">
              <Label htmlFor={nameId}>{t("web.admin.tv.live.field.name")}</Label>
              <Input
                id={nameId}
                value={name}
                maxLength={200}
                required
                className="max-w-md"
                aria-invalid={nameError || refusals.name ? true : undefined}
                aria-describedby={nameError || refusals.name ? `${nameId}-error` : undefined}
                onChange={(event) => {
                  setNameError(false);
                  setName(event.target.value);
                }}
              />
              <TvFieldError id={`${nameId}-error`}>
                {nameError ? t("web.admin.tv.live.field.nameRequired") : refusals.name}
              </TvFieldError>
            </div>

            {needsAddress ? (
              <AddressField
                value={address}
                onChange={(next) => {
                  setProblem(null);
                  setTested(null);
                  if (refusedAddress) {
                    setError("");
                    setRefusals(
                      Object.fromEntries(
                        Object.entries(refusals).filter(([key]) => !ADDRESS_FIELD.test(key)),
                      ),
                    );
                  }
                  setAddress(next);
                }}
                stored={false}
                files={kind !== "tuner"}
                what={kind}
                problem={problem}
                refusal={refusedAddress}
                inputId={addressId}
                // Said, never refused: a provider can have two lists at one address.
                warning={
                  again
                    ? t("web.admin.tv.live.new.duplicate.same", { name: again.name })
                    : undefined
                }
              />
            ) : null}

            {kind === "playlist" ? (
              <div className="space-y-1.5">
                <Label htmlFor={limitId}>{t("web.admin.tv.live.field.streamLimit")}</Label>
                <Input
                  id={limitId}
                  inputMode="numeric"
                  value={limit}
                  className="w-24"
                  aria-invalid={limitError || refusals.stream_limit ? true : undefined}
                  aria-describedby={`${limitId}-help`}
                  onChange={(event) => {
                    setLimitError(false);
                    setLimit(event.target.value);
                  }}
                />
                <TvFieldError id={`${limitId}-error`}>
                  {limitError
                    ? t("web.admin.tv.live.field.streamLimitInvalid")
                    : refusals.stream_limit}
                </TvFieldError>
                <p id={`${limitId}-help`} className="text-muted-foreground max-w-xl text-xs">
                  {t("web.admin.tv.live.field.streamLimitHelp")}
                </p>
              </div>
            ) : null}
          </fieldset>

          {tested ? (
            <TestResult
              result={tested}
              file={address.mode === "file" ? address.value.trim() : undefined}
            />
          ) : null}
          {error && !(needsAddress && refusedAddress) && !tunerRefusal && !refusals.name ? (
            <p role="alert" className="text-destructive text-sm">
              {typeof error === "string" ? error : <SourceLimitText refusal={error} />}
            </p>
          ) : null}

          <DialogFooter>
            <Button type="button" variant="ghost" disabled={work.pending} onClick={leave}>
              {t(added ? "web.ui.skipForNow" : "common.cancel")}
            </Button>
            {kind !== "guide" ? (
              <Button
                type="button"
                variant="outline"
                disabled={work.pending}
                onClick={() => void test()}
              >
                {working === "test"
                  ? t("web.admin.tv.live.test.running")
                  : t("web.admin.tv.live.test.run")}
              </Button>
            ) : null}
            <Button type="submit" disabled={work.pending}>
              {working === "create" ? t("web.ui.saving") : t("web.admin.tv.live.new.submit")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
