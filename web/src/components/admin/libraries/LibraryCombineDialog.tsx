import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ArrowRight, Check, Combine, Loader2, TriangleAlert } from "lucide-react";
import { RadioGroup } from "radix-ui";

import type { Library } from "@/api/types";
import { libraryCombineRefusal } from "@/api/v2/libraries";
import { v2ErrorText, V2ProblemError } from "@/api/v2/request";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent } from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { useCombineLibraries, useLibraryCombinePreview } from "@/hooks/queries/admin/libraries";
import { useAppLanguage, useT, type MessageKey, type Translate } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { holdsBookFormat, isBooksLibraryType, type LibraryContents } from "@/lib/bookFormats";
import { cn } from "@/lib/utils";

import {
  COMBINE_GROUPS,
  combineConsequences,
  combineRefusalText,
  knownLabel,
  knownNames,
  previewNames,
  type CombineGroup,
  type LibraryCombineNames,
  type LibraryCombinePair,
  type LibraryCombinePreview,
} from "./libraryCombine";
import {
  LIBRARY_DIALOG_CLASS,
  LibraryDialogFooter,
  LibraryDialogHeader,
} from "./LibraryDialogParts";

/** What the dialog opens for: a library to combine with another, or a pair to go on with. */
export type LibraryCombineRequest =
  /** `opener` takes the focus back; the menu item that was chosen is gone by then. */
  { library: Library; opener: HTMLElement | null } | { resume: LibraryCombinePair };

/** A second click of a double click on Continue must not start the job. */
const START_DELAY_MS = 600;

export function LibraryCombineDialog({
  request,
  libraries,
  onClose,
}: {
  request: LibraryCombineRequest | null;
  libraries: Library[];
  onClose: () => void;
}) {
  const openerRef = useRef<HTMLElement | null>(null);
  useEffect(() => {
    if (request) openerRef.current = "opener" in request ? request.opener : null;
  }, [request]);
  return (
    <Dialog open={request !== null} onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        className={cn(LIBRARY_DIALOG_CLASS, "max-h-[min(46rem,calc(100dvh-4rem))] sm:max-w-2xl")}
        onCloseAutoFocus={(event) => {
          if (!openerRef.current?.isConnected) return;
          event.preventDefault();
          openerRef.current.focus();
        }}
      >
        {request ? <CombineBody request={request} libraries={libraries} onClose={onClose} /> : null}
      </DialogContent>
    </Dialog>
  );
}

function CombineBody({
  request,
  libraries,
  onClose,
}: {
  request: LibraryCombineRequest;
  libraries: Library[];
  onClose: () => void;
}) {
  const resume = "resume" in request ? request.resume : null;
  const [chosen, setChosen] = useState<LibraryCombinePair | null>(null);
  const [previewing, setPreviewing] = useState(resume !== null);
  const pair = resume ?? chosen;
  if (previewing && pair) {
    return (
      <PreviewStep
        pair={pair}
        libraries={libraries}
        onBack={resume ? undefined : () => setPreviewing(false)}
        onStarted={onClose}
      />
    );
  }
  return "library" in request ? (
    <ChooseStep
      library={request.library}
      libraries={libraries}
      pair={chosen}
      onChange={setChosen}
      onContinue={() => setPreviewing(true)}
    />
  ) : null;
}

/** "Audiobooks and ebooks · 2 folders" */
function librarySummary(t: Translate, library: LibraryContents, folders: number, books?: number) {
  const audiobooks = holdsBookFormat(library, "audiobook");
  const formats: MessageKey =
    audiobooks && holdsBookFormat(library, "ebook")
      ? "web.admin.libraries.combine.formats.both"
      : audiobooks
        ? "web.admin.common.libraryEditor.formats.audiobooks"
        : "web.admin.common.libraryEditor.formats.ebooks";
  return [
    books === undefined
      ? t(formats)
      : t("web.library.browse.countBooks", {
          count: books,
          shown: books.toLocaleString(formatLocale()),
        }),
    t("web.admin.libraries.list.folderCount", { count: folders }),
  ].join(" · ");
}

function ChooseStep({
  library,
  libraries,
  pair,
  onChange,
  onContinue,
}: {
  library: Library;
  libraries: Library[];
  pair: LibraryCombinePair | null;
  onChange: (pair: LibraryCombinePair) => void;
  onContinue: () => void;
}) {
  const t = useT();
  const withId = useId();
  const staysId = useId();
  const helpId = useId();
  const others = libraries.filter(
    (candidate) => candidate.id !== library.id && isBooksLibraryType(candidate.type),
  );
  const free = others.filter((candidate) => !candidate.combining);
  const current: LibraryCombinePair | null =
    pair ?? (free.length === 1 ? { targetId: library.id, sourceId: free[0]!.id } : null);
  const other = others.find(({ id }) => id === current?.sourceId || id === current?.targetId);
  const labelOf = ({ id }: Library) => knownLabel(t, id, libraries);

  return (
    <>
      <LibraryDialogHeader
        icon={Combine}
        title={t("web.admin.libraries.combine.title")}
        description={t("web.admin.libraries.combine.choose.description")}
      />
      <div className="overlay-scroll min-h-0 flex-1 space-y-5 overflow-y-auto px-4 py-5 wrap-anywhere sm:px-6">
        <div className="space-y-1.5">
          <Label id={withId}>
            {t("web.admin.libraries.combine.choose.with", { library: labelOf(library) })}
          </Label>
          <RadioGroup.Root
            aria-labelledby={withId}
            value={other ? String(other.id) : null}
            onValueChange={(id) => onChange({ targetId: library.id, sourceId: Number(id) })}
            className="space-y-2"
          >
            {others.map((candidate) => {
              const selected = other?.id === candidate.id;
              return (
                <RadioGroup.Item
                  key={candidate.id}
                  value={String(candidate.id)}
                  disabled={candidate.combining !== undefined}
                  className={cn(
                    "flex min-h-11 w-full items-center gap-3 rounded-xl border px-3.5 py-2.5 text-start transition-colors duration-150 disabled:cursor-not-allowed disabled:opacity-60",
                    selected
                      ? "border-primary/50 bg-primary/10"
                      : "border-border bg-surface enabled:hover:bg-surface-hover",
                  )}
                >
                  <span className="min-w-0 flex-1">
                    <span
                      dir="auto"
                      className="block w-fit max-w-full text-sm font-medium wrap-anywhere"
                    >
                      {labelOf(candidate)}
                    </span>
                    <span className="text-muted-foreground block text-xs">
                      {candidate.combining
                        ? t("web.admin.libraries.combine.choose.busy")
                        : librarySummary(t, candidate, candidate.paths.length)}
                    </span>
                  </span>
                  <Check
                    className={cn("size-4 shrink-0", !selected && "invisible")}
                    aria-hidden="true"
                  />
                </RadioGroup.Item>
              );
            })}
          </RadioGroup.Root>
          {others.length < libraries.length - 1 ? (
            <p className="text-muted-foreground text-xs leading-relaxed">
              {t("web.admin.libraries.combine.choose.onlyBooks")}
            </p>
          ) : null}
        </div>

        {other && current ? (
          <div className="space-y-1.5">
            <Label id={staysId}>{t("web.admin.libraries.combine.choose.stays")}</Label>
            <RadioGroup.Root
              aria-labelledby={staysId}
              aria-describedby={helpId}
              value={String(current.targetId)}
              onValueChange={(id) =>
                onChange(
                  Number(id) === library.id
                    ? { targetId: library.id, sourceId: other.id }
                    : { targetId: other.id, sourceId: library.id },
                )
              }
              className="border-border bg-surface grid grid-cols-2 gap-1 rounded-xl border p-1"
            >
              {[library, other].map((candidate) => {
                const selected = current.targetId === candidate.id;
                return (
                  <RadioGroup.Item
                    key={candidate.id}
                    value={String(candidate.id)}
                    className={cn(
                      "min-h-11 min-w-0 rounded-lg px-2 py-1 text-sm font-medium transition-colors duration-150 sm:min-h-9.5",
                      selected
                        ? "bg-primary text-primary-foreground"
                        : "text-muted-foreground hover:text-foreground",
                    )}
                  >
                    <span dir="auto" className="block wrap-anywhere">
                      {labelOf(candidate)}
                    </span>
                  </RadioGroup.Item>
                );
              })}
            </RadioGroup.Root>
            <p
              id={helpId}
              aria-live="polite"
              className="text-muted-foreground text-xs leading-relaxed"
            >
              {t("web.admin.libraries.combine.choose.staysHelp", knownNames(t, current, libraries))}
            </p>
          </div>
        ) : null}
      </div>
      <LibraryDialogFooter>
        <DialogClose asChild>
          <Button type="button" variant="ghost" className="h-11 sm:h-9">
            {t("common.cancel")}
          </Button>
        </DialogClose>
        <Button
          type="button"
          className="h-11 flex-1 sm:h-9 sm:flex-none"
          disabled={!current}
          onClick={() => {
            onChange(current!);
            onContinue();
          }}
        >
          {t("web.ui.continue")}
        </Button>
      </LibraryDialogFooter>
    </>
  );
}

function PreviewStep({
  pair,
  libraries,
  onBack,
  onStarted,
}: {
  pair: LibraryCombinePair;
  libraries: Library[];
  onBack?: () => void;
  onStarted: () => void;
}) {
  const t = useT();
  const query = useLibraryCombinePreview(pair);
  const combine = useCombineLibraries();
  const [outdated, setOutdated] = useState(false);
  const bodyRef = useRef<HTMLDivElement>(null);
  const permanentId = useId();
  // While a preview is read again, the old one must neither be read nor started.
  const preview = query.isFetching || query.isError ? undefined : query.data;
  const names = preview ? previewNames(t, preview, libraries) : null;
  const ready = useSettled(preview !== undefined);
  // Set at once: a second click can come before the mutation's state is rendered.
  const starting = useRef(false);

  // The button that opened this step is gone. Focus on the text, not on the button that starts.
  useEffect(() => bodyRef.current?.focus(), []);

  function start() {
    if (!preview || starting.current) return;
    starting.current = true;
    combine.mutate(
      { ...pair, revision: preview.revision },
      {
        onSuccess: onStarted,
        onError: (error) => {
          starting.current = false;
          if (libraryCombineRefusal(error)?.code !== "preview_outdated") return;
          setOutdated(true);
          combine.reset();
          void query.refetch();
        },
      },
    );
  }

  let startLabel = t("web.admin.libraries.combine.title");
  if (preview?.interrupted) startLabel = t("web.admin.libraries.combine.continue");
  else if (names) startLabel = t("web.admin.libraries.combine.start", names);

  const error = combine.error ?? (query.isFetching ? null : query.error);
  // It is above the preview, which the admin may have scrolled down.
  useEffect(() => {
    if (error) bodyRef.current?.scrollTo?.({ top: 0 });
  }, [error]);

  return (
    <>
      <LibraryDialogHeader
        icon={Combine}
        title={t("web.admin.libraries.combine.title")}
        description={
          names
            ? t("web.admin.libraries.combine.preview.description", names)
            : t("web.admin.libraries.combine.choose.description")
        }
      />
      <div
        ref={bodyRef}
        tabIndex={-1}
        className="overlay-scroll min-h-0 flex-1 space-y-4 overflow-y-auto px-4 py-5 wrap-anywhere outline-none sm:px-6"
      >
        {error ? (
          <Refused
            error={error}
            // A refused preview has no names, so these are the ones the page knows.
            names={names ?? knownNames(t, pair, libraries)}
            starting={combine.isError}
          />
        ) : null}
        {outdated ? (
          <Notice>{t("web.admin.libraries.combine.refused.outdated")}</Notice>
        ) : preview?.interrupted ? (
          <Notice>{t("web.admin.libraries.combine.preview.agreed")}</Notice>
        ) : null}
        {preview && names ? (
          <PreviewDetails preview={preview} names={names} />
        ) : query.isFetching ? (
          <p
            role="status"
            className="text-muted-foreground flex items-center justify-center gap-2 py-10 text-sm"
          >
            <Loader2 className="size-4 animate-spin" aria-hidden="true" />
            {t("web.admin.libraries.combine.preview.loading")}
          </p>
        ) : null}
      </div>
      <LibraryDialogFooter>
        {/* Outside the part that scrolls, so nobody starts without having it in view. */}
        {preview ? (
          <p
            id={permanentId}
            className="flex basis-full items-start gap-2.5 pb-1 text-xs leading-relaxed wrap-anywhere sm:pb-0"
          >
            <TriangleAlert className="text-warning mt-px size-4 shrink-0" aria-hidden="true" />
            <span>{t("web.admin.libraries.combine.preview.permanent")}</span>
          </p>
        ) : null}
        {onBack ? (
          <Button
            type="button"
            variant="ghost"
            className="h-11 sm:h-9"
            disabled={combine.isPending}
            onClick={onBack}
          >
            {t("common.back")}
          </Button>
        ) : (
          <DialogClose asChild>
            <Button type="button" variant="ghost" className="h-11 sm:h-9">
              {t("common.cancel")}
            </Button>
          </DialogClose>
        )}
        {query.isError && !query.isFetching ? (
          <Button
            type="button"
            className="h-11 flex-1 sm:h-9 sm:flex-none"
            onClick={() => void query.refetch()}
          >
            {t("common.tryAgain")}
          </Button>
        ) : (
          <Button
            type="button"
            variant={preview?.interrupted ? "default" : "destructive"}
            className="h-auto min-h-11 min-w-0 flex-1 py-1.5 whitespace-normal sm:min-h-9 sm:flex-none"
            disabled={!ready || combine.isPending}
            aria-describedby={permanentId}
            onClick={start}
          >
            {combine.isPending ? <Loader2 className="animate-spin" aria-hidden="true" /> : null}
            <span className="min-w-0 wrap-anywhere">{startLabel}</span>
          </Button>
        )}
      </LibraryDialogFooter>
    </>
  );
}

/** Whether `on` has held for START_DELAY_MS. */
function useSettled(on: boolean): boolean {
  const [settled, setSettled] = useState(false);
  useEffect(() => {
    if (!on) return;
    const timer = window.setTimeout(() => setSettled(true), START_DELAY_MS);
    return () => {
      window.clearTimeout(timer);
      setSettled(false);
    };
  }, [on]);
  return on && settled;
}

function Notice({ title, children }: { title?: string; children: ReactNode }) {
  return (
    <div
      role="alert"
      className="border-warning/40 bg-warning/10 space-y-1 rounded-xl border px-3.5 py-3 text-sm"
    >
      {title ? <p className="font-medium">{title}</p> : null}
      <p className={cn(title && "text-muted-foreground text-xs leading-relaxed")}>{children}</p>
    </div>
  );
}

function Refused({
  error,
  names,
  starting,
}: {
  error: Error;
  names: LibraryCombineNames;
  /** It was the start that failed, not the preview. */
  starting: boolean;
}) {
  const t = useT();
  const refusal = combineRefusalText(t, error, names);
  if (refusal) {
    return <Notice title={t("web.admin.libraries.combine.refused.title")}>{refusal}</Notice>;
  }
  if (!starting) {
    return (
      <Notice title={t("web.admin.libraries.combine.refused.failed")}>
        {v2ErrorText(error, t("web.admin.libraries.combine.refused.noAnswer"))}
      </Notice>
    );
  }
  // Without an answer nobody knows whether it started. The server starts it only once.
  return error instanceof V2ProblemError ? (
    <Notice title={t("web.admin.libraries.combine.refused.startFailed")}>{error.message}</Notice>
  ) : (
    <Notice title={t("web.admin.libraries.combine.refused.startUnclear")}>
      {t("web.admin.libraries.combine.refused.startUnclearHelp")}
    </Notice>
  );
}

const GROUP_TITLES: Record<CombineGroup, MessageKey> = {
  access: "web.admin.libraries.combine.group.access",
  visibility: "web.admin.libraries.combine.group.visibility",
  removed: "web.admin.libraries.combine.group.removed",
  kept: "web.admin.libraries.combine.group.kept",
  review: "web.admin.libraries.combine.group.review",
};

function PreviewDetails({
  preview,
  names,
}: {
  preview: LibraryCombinePreview;
  names: LibraryCombineNames;
}) {
  // The consequences come from a plain helper.
  useAppLanguage();
  const t = useT();
  const { source, target, book_formats: formats } = preview;
  const groups = combineConsequences(t, preview.consequences, names);
  const folded = COMBINE_GROUPS.filter((group) => group !== "access" && groups[group].length > 0);
  return (
    <>
      <div className="space-y-2">
        <div className="grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] items-center gap-2 sm:gap-3">
          <Side
            library={source}
            name={names.source}
            label={t("web.admin.libraries.combine.preview.adds")}
          />
          <ArrowRight className="text-muted-foreground size-4" aria-hidden="true" />
          <Side
            library={target}
            name={names.target}
            label={t("web.admin.libraries.combine.preview.stays")}
            stays
          />
        </div>
        <p className="text-muted-foreground text-xs">
          {t("web.admin.libraries.combine.preview.result", {
            target: names.target,
            formats: formats.length > 1 ? "both" : (formats[0] ?? "both"),
          })}
        </p>
      </div>

      {groups.access.length > 0 ? (
        <section className="border-warning/40 bg-warning/10 space-y-2 rounded-xl border px-3.5 py-3">
          <h3 className="text-sm font-semibold">{t(GROUP_TITLES.access)}</h3>
          <Lines lines={groups.access} />
          <p className="text-muted-foreground text-xs leading-relaxed">
            {t("web.admin.libraries.combine.group.accessHelp")}
          </p>
        </section>
      ) : (
        <p className="flex items-center gap-2 text-sm">
          <Check className="text-success size-4 shrink-0" aria-hidden="true" />
          {t("web.admin.libraries.combine.group.accessNone")}
        </p>
      )}

      {folded.length > 0 ? (
        <Accordion
          type="multiple"
          // What people will see comes right after who sees it, so it is not folded away.
          defaultValue={["visibility"]}
          className="border-border bg-surface rounded-xl border"
        >
          {folded.map((group) => (
            <AccordionItem key={group} value={group} className="border-border px-3.5">
              <AccordionTrigger className="min-h-11 items-center py-2.5">
                <span className="flex min-w-0 flex-1 flex-wrap items-baseline justify-between gap-x-3">
                  <span className="font-semibold">{t(GROUP_TITLES[group])}</span>
                  <span className="text-muted-foreground text-xs font-normal tabular-nums">
                    {t("web.admin.libraries.combine.preview.changes", {
                      count: groups[group].length,
                    })}
                  </span>
                </span>
              </AccordionTrigger>
              <AccordionContent className="pb-3">
                <Lines lines={groups[group]} />
              </AccordionContent>
            </AccordionItem>
          ))}
        </Accordion>
      ) : null}
    </>
  );
}

function Side({
  library,
  name,
  label,
  stays = false,
}: {
  library: LibraryCombinePreview["target"];
  name: string;
  label: string;
  stays?: boolean;
}) {
  const t = useT();
  const contents = {
    type: "books",
    book_formats: library.book_formats as LibraryContents["book_formats"],
  };
  return (
    <div
      className={cn(
        "min-w-0 space-y-0.5 self-stretch rounded-xl border px-3.5 py-2.5",
        stays ? "border-primary/50 bg-primary/10" : "border-border bg-surface",
      )}
    >
      <p className="text-muted-foreground text-xs">{label}</p>
      <p dir="auto" className="w-fit max-w-full text-sm font-medium wrap-anywhere">
        {name}
      </p>
      <p className="text-muted-foreground text-xs tabular-nums">
        {librarySummary(t, contents, library.paths.length, library.books)}
      </p>
    </div>
  );
}

function Lines({ lines }: { lines: string[] }) {
  return (
    <ul className="marker:text-muted-foreground list-disc space-y-1 ps-5 text-sm">
      {lines.map((line) => (
        <li key={line} className="wrap-anywhere">
          {line}
        </li>
      ))}
    </ul>
  );
}
