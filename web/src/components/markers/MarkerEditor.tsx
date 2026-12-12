import { useMemo, useState } from "react";
import { Loader2, RotateCcw, Trash2 } from "lucide-react";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import type {
  FileMarkersResponse,
  FileVersion,
  MarkerEditAuditEntry,
  MarkerKind,
  MarkerSegment,
  PlaybackVariant,
  SetMarkersRequest,
} from "@/api/types";
import { MARKER_KINDS, MARKER_LABEL_KEYS, formatClock, parseClock } from "@/lib/markers";
import { type MessageKey, numberText, type Translate, useT } from "@/i18n";
import {
  useFileMarkerHistory,
  useFileMarkers,
  useMarkerCapabilities,
  useItemMarkerHistory,
  useItemMarkers,
  useResetFileMarkers,
  useSetFileMarkers,
  useSetItemMarkers,
} from "@/hooks/queries/markers";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { formatTime, preferredDateLocale } from "@/lib/datetime";
import { buildDetailLine, buildQualitySummary } from "@/pages/ItemDetail/components/VersionFlyout";
import { buildEditionOptions } from "@/pages/ItemDetail/components/versionOptions";

interface MarkerEditorProps {
  itemId: string;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /**
   * The item's versions. Markers are stored per file, so with versions the
   * editor edits one version's file, and offers a picker when there are
   * several. Without them it edits the item's primary file.
   */
  versions?: FileVersion[];
  playbackVariants?: PlaybackVariant[];
  /** The version the editor starts on: the one the title page plays. */
  defaultFileId?: number;
}

interface VersionOption {
  fileId: number;
  label: string;
  fileName?: string;
  /** Size and source, shown when another version has the same label. */
  detail?: string;
  /** The file name is shown too when label and detail still match another's. */
  showFileName?: boolean;
}

/**
 * The versions the editor offers, in the version picker's order and wording.
 * Versions that would read the same add the picker's size and source line,
 * and then their file name.
 */
function markerVersionOptions(
  t: Translate,
  versions: FileVersion[] | undefined,
  playbackVariants: PlaybackVariant[] | undefined,
): VersionOption[] {
  if (!versions?.length) return [];
  const editions = buildEditionOptions(t, playbackVariants, versions);
  // Each version, then the later parts of split presentations: markers
  // belong to each part's own file.
  const options = editions.flatMap((edition) =>
    [...edition.versions, ...edition.allVersions.filter((v) => !edition.versions.includes(v))].map(
      (version) => {
        const quality = buildQualitySummary(version);
        const detail = buildDetailLine(version);
        const summary =
          quality || detail || t("web.detail.versions.fileIdFallback", { id: version.file_id });
        let label = editions.length > 1 ? `${edition.label} · ${summary}` : summary;
        // Parts of a split title share a quality; name the part.
        const part = version.presentation_part_index;
        if ((version.presentation_part_total ?? 0) > 1 && part != null) {
          label = t("web.issues.version.part", { label, part });
        }
        return {
          fileId: version.file_id,
          label,
          fileName: version.file_name,
          detail: quality ? detail : "",
        };
      },
    ),
  );
  const sameLabel = (a: VersionOption, b: VersionOption) => a !== b && a.label === b.label;
  const withDetail = options.map((option) => ({
    ...option,
    detail: options.some((o) => sameLabel(o, option)) ? option.detail : undefined,
  }));
  return withDetail.map((option) => ({
    ...option,
    showFileName:
      !!option.fileName &&
      withDetail.some((o) => sameLabel(o, option) && o.detail === option.detail),
  }));
}

/** Joins an option's parts, as the version picker does. */
const SEPARATOR = " · ";

/**
 * An option's text, as one span so the select's flex row doesn't gap it; a
 * file name reads in its own direction.
 */
function VersionOptionText({ option }: { option: VersionOption }) {
  const text = [option.label, option.detail].filter(Boolean).join(SEPARATOR);
  return (
    <span>
      {text}
      {option.showFileName && (
        <>
          {SEPARATOR}
          <span dir="auto">{option.fileName}</span>
        </>
      )}
    </span>
  );
}

type FieldState = Record<MarkerKind, { start: string; end: string }>;

function fieldsFromResponse(data: FileMarkersResponse): FieldState {
  return {
    intro: { start: formatClock(data.intro.start), end: formatClock(data.intro.end) },
    recap: { start: formatClock(data.recap.start), end: formatClock(data.recap.end) },
    credits: { start: formatClock(data.credits.start), end: formatClock(data.credits.end) },
    preview: { start: formatClock(data.preview.start), end: formatClock(data.preview.end) },
  };
}

/**
 * Curator dialog for editing a catalog item's intro/recap/credits/preview
 * markers by typing timecodes. Markers belong to one file, so an item with
 * several versions gets a version picker. Edits save as source="manual" via
 * the authenticated markers API.
 */
export function MarkerEditor({ open, onOpenChange, ...body }: MarkerEditorProps) {
  const t = useT();
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("web.markers.editTitle")}</DialogTitle>
          <DialogDescription>{t("web.markers.dialog.description")}</DialogDescription>
        </DialogHeader>
        <MarkerEditorBody {...body} onClose={() => onOpenChange(false)} />
      </DialogContent>
    </Dialog>
  );
}

/**
 * The dialog's contents. They mount with each opening and unmount on close, so
 * each opening starts on the title page's version, and a save still running
 * from an earlier opening can't close or lock this one.
 */
function MarkerEditorBody({
  itemId,
  versions,
  playbackVariants,
  defaultFileId,
  onClose,
}: Omit<MarkerEditorProps, "open" | "onOpenChange"> & { onClose: () => void }) {
  const t = useT();
  const isAdmin = useIsActingAdmin();
  const options = useMemo(
    () => markerVersionOptions(t, versions, playbackVariants),
    [t, versions, playbackVariants],
  );
  // Starts on the version the title page played when the dialog opened, so a
  // title refresh that moves the page's default doesn't swap the file mid-edit.
  const [pickedFileId, setPickedFileId] = useState(defaultFileId);
  // The picked version, else the one the title page plays, else the first.
  const offered = (id: number | undefined) => options.find((o) => o.fileId === id);
  const selected = offered(pickedFileId) ?? offered(defaultFileId) ?? options[0];
  const fileId = selected?.fileId;
  const byFile = fileId != null;

  const itemMarkers = useItemMarkers(itemId, { enabled: !byFile });
  const fileMarkers = useFileMarkers(itemId, fileId, { enabled: byFile });
  const itemHistory = useItemMarkerHistory(itemId, { enabled: isAdmin && !byFile, limit: 25 });
  const fileHistory = useFileMarkerHistory(fileId, { enabled: isAdmin && byFile, limit: 25 });
  const setItemMarkers = useSetItemMarkers(itemId);
  const setFileMarkers = useSetFileMarkers(itemId);
  const resetMarkers = useResetFileMarkers(itemId);
  const capabilities = useMarkerCapabilities();
  const canReset = !capabilities.isError && capabilities.data?.manual_reset === true;
  const saving = setItemMarkers.isPending || setFileMarkers.isPending || resetMarkers.isPending;
  const save = (body: SetMarkersRequest, onSaved: () => void) => {
    if (fileId != null) setFileMarkers.mutate({ fileId, body }, { onSuccess: onSaved });
    else setItemMarkers.mutate(body, { onSuccess: onSaved });
  };
  const markers = byFile ? fileMarkers : itemMarkers;
  const { data, isError } = markers;
  // The form pins the markers it opens with, so a stale cached read (another
  // writer, such as the provider fill after a reset, may have moved them) waits for
  // the read this opening starts instead of filling the fields. Once the form
  // on screen shows, a later refetch never swaps it for the spinner, which
  // would drop unsaved edits; switching versions starts that wait again.
  const formKey = fileId ?? "item";
  const [shownForm, setShownForm] = useState<number | "item" | null>(null);
  const formShown = shownForm === formKey;
  const isLoading =
    markers.isLoading ||
    (!formShown && markers.isStale && markers.isFetching && !markers.isFetchedAfterMount);
  if (!formShown && data && !isLoading) setShownForm(formKey);
  const history = byFile ? fileHistory : itemHistory;

  return (
    <>
      {options.length > 1 && selected && (
        <div className="grid grid-cols-[5.5rem_1fr] items-center gap-x-2 gap-y-1">
          <span className="text-sm font-medium">{t("web.detail.versions.versionButton")}</span>
          <Select
            value={String(selected.fileId)}
            disabled={saving}
            onValueChange={(v) => setPickedFileId(Number(v))}
          >
            <SelectTrigger
              aria-label={t("web.detail.versions.versionButton")}
              className="w-full min-w-0 *:data-[slot=select-value]:min-w-0 [&_[data-slot=select-value]>span]:truncate"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {options.map((option) => (
                <SelectItem key={option.fileId} value={String(option.fileId)}>
                  <VersionOptionText option={option} />
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {selected.fileName && (
            <span
              dir="auto"
              className="text-muted-foreground col-start-2 w-fit max-w-full truncate text-xs"
            >
              {selected.fileName}
            </span>
          )}
        </div>
      )}

      {isLoading ? (
        <div className="text-muted-foreground flex items-center justify-center py-8">
          <Loader2 className="size-5 animate-spin" />
        </div>
      ) : isError || !data ? (
        <p className="text-destructive py-6 text-center text-sm">
          {t("web.markers.dialog.loadFailed")}
        </p>
      ) : (
        // Keyed by file id so the form re-initializes from fresh data without
        // a state-syncing effect.
        <MarkerEditorForm
          key={data.file_id}
          data={data}
          save={save}
          // The file the form read, which an item read names too.
          reset={
            canReset
              ? (onReset) => resetMarkers.mutate(data.file_id, { onSuccess: onReset })
              : undefined
          }
          saving={saving}
          history={isAdmin ? (history.data ?? []) : []}
          historyLoading={isAdmin && history.isLoading}
          showHistory={isAdmin}
          onClose={onClose}
        />
      )}
    </>
  );
}

function MarkerEditorForm({
  data,
  save,
  reset,
  saving,
  history,
  historyLoading,
  showHistory,
  onClose,
}: {
  data: FileMarkersResponse;
  save: (body: SetMarkersRequest, onSaved: () => void) => void;
  /** Absent when the server cannot reset markers. */
  reset?: (onReset: () => void) => void;
  saving: boolean;
  history: MarkerEditAuditEntry[];
  historyLoading: boolean;
  showHistory: boolean;
  onClose: () => void;
}) {
  const t = useT();
  // The markers the fields started from. Save compares against these, not the
  // latest query data, so a marker that changed elsewhere after the dialog
  // opened isn't sent back as an edit.
  const [initialMarkers] = useState(data);
  const [fields, setFields] = useState<FieldState>(() => fieldsFromResponse(initialMarkers));
  const [error, setError] = useState<string | null>(null);
  const [confirmReset, setConfirmReset] = useState(false);
  // A marker set or removed by hand keeps detection and providers away from
  // its kind until it is handed back.
  const canReset =
    reset != null && MARKER_KINDS.some((kind) => initialMarkers[kind].source === "manual");

  const setField = (kind: MarkerKind, edge: "start" | "end", value: string) => {
    setFields((prev) => ({ ...prev, [kind]: { ...prev[kind], [edge]: value } }));
    setError(null);
  };

  const clearKind = (kind: MarkerKind) => {
    setFields((prev) => ({ ...prev, [kind]: { start: "", end: "" } }));
    setError(null);
  };

  const handleSave = () => {
    const body: SetMarkersRequest = {};
    for (const kind of MARKER_KINDS) {
      const { start: startStr, end: endStr } = fields[kind];
      const original = initialMarkers[kind];
      const hadValue = original.start != null || original.end != null;

      if (startStr.trim() === "" && endStr.trim() === "") {
        if (hadValue) body[kind] = null; // explicit clear
        continue;
      }

      const start = parseClock(startStr);
      const end = parseClock(endStr);
      if (start == null || end == null || Number.isNaN(start) || Number.isNaN(end)) {
        setError(t("web.markers.dialog.needBoth", { kind: t(MARKER_LABEL_KEYS[kind]) }));
        return;
      }
      if (end <= start) {
        setError(t("web.markers.dialog.endBeforeStart", { kind: t(MARKER_LABEL_KEYS[kind]) }));
        return;
      }
      // Inputs carry whole-second precision; round the (possibly fractional)
      // stored values before comparing so an untouched marker isn't resaved
      // as "manual" with a rounded timestamp.
      const origStart = original.start == null ? null : Math.round(original.start);
      const origEnd = original.end == null ? null : Math.round(original.end);
      if (origStart === start && origEnd === end) continue; // unchanged
      body[kind] = { start, end };
    }

    if (Object.keys(body).length === 0) {
      onClose();
      return;
    }
    save(body, onClose);
  };

  return (
    <>
      <div className="grid gap-3 py-1">
        {MARKER_KINDS.map((kind) => {
          const label = t(MARKER_LABEL_KEYS[kind]);
          return (
            <div key={kind} className="grid grid-cols-[5.5rem_1fr_1fr_auto] items-center gap-2">
              <span className="text-sm font-medium">{label}</span>
              <Input
                aria-label={t("web.markers.dialog.startLabel", { kind: label })}
                placeholder={t("web.markers.dialog.startPlaceholder")}
                value={fields[kind].start}
                onChange={(e) => setField(kind, "start", e.target.value)}
              />
              <Input
                aria-label={t("web.markers.dialog.endLabel", { kind: label })}
                placeholder={t("web.markers.dialog.endPlaceholder")}
                value={fields[kind].end}
                onChange={(e) => setField(kind, "end", e.target.value)}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.markers.dialog.clearLabel", { kind: label })}
                onClick={() => clearKind(kind)}
              >
                <Trash2 className="size-4" />
              </Button>
            </div>
          );
        })}
      </div>

      {error && <p className="text-destructive text-sm">{error}</p>}

      {showHistory && <MarkerHistory rows={history} isLoading={historyLoading} />}

      <DialogFooter>
        {canReset && (
          <Button
            variant="ghost"
            className="sm:me-auto"
            disabled={saving}
            onClick={() => setConfirmReset(true)}
          >
            <RotateCcw className="size-4" />
            {t("web.markers.dialog.useAutomatic")}
          </Button>
        )}
        <Button variant="outline" onClick={onClose}>
          {t("common.cancel")}
        </Button>
        <Button onClick={handleSave} disabled={saving}>
          {saving && <Loader2 className="size-4 animate-spin" />}
          {t("web.markers.save")}
        </Button>
      </DialogFooter>

      <ConfirmDialog
        open={confirmReset}
        onOpenChange={setConfirmReset}
        title={t("web.markers.dialog.useAutomaticTitle")}
        description={t("web.markers.dialog.useAutomaticDescription")}
        confirmLabel={t("web.markers.dialog.useAutomatic")}
        variant="destructive"
        irreversible
        isPending={saving}
        onConfirm={() =>
          reset?.(() => {
            setConfirmReset(false);
            onClose();
          })
        }
      />
    </>
  );
}

const HISTORY_ACTION_KEYS: Record<MarkerEditAuditEntry["action"], MessageKey> = {
  set: "web.markers.history.set",
  clear: "web.markers.history.cleared",
  reset: "web.markers.history.reset",
};

function MarkerHistory({ rows, isLoading }: { rows: MarkerEditAuditEntry[]; isLoading: boolean }) {
  const t = useT();
  return (
    <div className="border-border mt-2 border-t pt-3">
      <div className="mb-2 flex items-center justify-between">
        <h3 className="text-sm font-medium">{t("web.markers.history.title")}</h3>
        {isLoading && <Loader2 className="text-muted-foreground size-4 animate-spin" />}
      </div>
      {rows.length === 0 && !isLoading ? (
        <p className="text-muted-foreground text-sm">{t("web.markers.history.empty")}</p>
      ) : (
        <div className="max-h-48 overflow-y-auto">
          {rows.map((row) => (
            <div
              key={row.id}
              className="border-border grid gap-1 border-b py-2 last:border-b-0 sm:grid-cols-[8rem_1fr]"
            >
              <div className="text-muted-foreground text-xs">
                <div>{formatHistoryDate(row.created_at)}</div>
                <div>{row.username ?? t("web.markers.history.unknownUser")}</div>
              </div>
              <div className="text-sm">
                <div className="font-medium">
                  {t(HISTORY_ACTION_KEYS[row.action], {
                    kind: segmentLabel(t, row.segment),
                  })}
                </div>
                <div className="text-muted-foreground font-mono text-xs">
                  {t("web.markers.history.change", {
                    before: formatHistoryRange(t, row.before),
                    after: formatHistoryRange(t, row.after),
                  })}
                </div>
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

/** A history row's marker kind; one this build doesn't know shows as sent. */
function segmentLabel(t: Translate, segment: MarkerKind): string {
  const key = MARKER_LABEL_KEYS[segment] as MessageKey | undefined;
  return key ? t(key) : segment;
}

function formatHistoryRange(t: Translate, marker: MarkerSegment | null): string {
  if (!marker || marker.start == null || marker.end == null) return t("web.markers.history.none");
  return numberText(`${formatClock(marker.start)}-${formatClock(marker.end)}`);
}

function formatHistoryDate(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  const day = date.toLocaleDateString(preferredDateLocale(), { month: "short", day: "numeric" });
  return `${day}, ${formatTime(date)}`;
}
