import { useId, useState } from "react";
import type { ReactNode } from "react";
import {
  ArrowDown,
  ArrowUp,
  BookOpen,
  ChevronDown,
  ChevronRight,
  FolderOpen,
  FolderSearch,
  Headphones,
  LibraryBig,
  Loader2,
  Plus,
  Trash2,
  type LucideIcon,
} from "lucide-react";
import { RadioGroup } from "radix-ui";
import { Link } from "react-router";

import type { BookFormat } from "@/api/types";
import FolderBrowser from "@/components/FolderBrowser";
import PathAutocompleteInput from "@/components/PathAutocompleteInput";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useLibraryRealtimeMonitoring } from "@/hooks/queries/admin/libraries";
import { numberText, useAppLanguage, useT, type MessageKey, type Translate } from "@/i18n";
import { BOOK_FORMATS } from "@/lib/bookFormats";
import { cn } from "@/lib/utils";
import { asProvider, otherProvider, providerLabel, PROVIDERS } from "@/lib/seriesOrdering";
import { extraKindGroupLabel, PROVIDER_TRAILER_KINDS } from "@/lib/extraKinds";
import { languageOptions } from "@/player/utils/languageNames";

import { BOX_SET_MIN_MOVIE_OPTIONS, LIBRARY_TYPES } from "./libraryTypes";
import {
  REALTIME_MONITORING_SETTINGS_PATH,
  realtimeMonitoringNeedsAttention,
  realtimeMonitoringStatusText,
} from "./realtimeMonitoring";
import { contentLevelLabel } from "./useLibraryForm";
import type { LevelChainItem, LibraryFormController } from "./useLibraryForm";
import { LibraryTranslatePanel } from "./LibraryTranslatePanel";

// An example folder path, which is data in every language.
const FOLDER_PATH_PLACEHOLDER = "/mnt/media/movies";

// A library's metadata_language is a bare ISO 639-1 code; the server rejects
// regional tags such as pt-BR, so the picker leaves them out.
function libraryMetadataLanguages() {
  return languageOptions().filter((lang) => /^[a-z]{2}$/.test(lang.code));
}

// Widens a switch's hit area to 44px on a phone without changing how it looks.
const SWITCH_TOUCH_TARGET =
  "relative max-sm:after:absolute max-sm:after:-inset-x-2 max-sm:after:-inset-y-3.5";

// Grows a native checkbox to a comfortable tap size on a phone.
const CHECKBOX_SIZE = "size-5 shrink-0 sm:size-3.5";

function SettingCard({
  htmlFor,
  title,
  description,
  children,
  footer,
}: {
  htmlFor?: string;
  title: string;
  description: string;
  children: ReactNode;
  footer?: ReactNode;
}) {
  return (
    <div className="border-border bg-surface rounded-xl border p-3.5">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <Label htmlFor={htmlFor}>{title}</Label>
          <p className="text-muted-foreground text-xs leading-relaxed">{description}</p>
          {footer}
        </div>
        {children}
      </div>
    </div>
  );
}

const FORMAT_CHOICES: ReadonlyArray<{
  formats: readonly BookFormat[];
  icon: LucideIcon;
  label: MessageKey;
  help: MessageKey;
}> = [
  {
    formats: BOOK_FORMATS,
    icon: LibraryBig,
    label: "web.admin.common.libraryEditor.formats.both",
    help: "web.admin.common.libraryEditor.formats.bothHelp",
  },
  {
    formats: ["audiobook"],
    icon: Headphones,
    label: "web.admin.common.libraryEditor.formats.audiobooks",
    help: "web.admin.common.libraryEditor.formats.audiobooksHelp",
  },
  {
    formats: ["ebook"],
    icon: BookOpen,
    label: "web.admin.common.libraryEditor.formats.ebooks",
    help: "web.admin.common.libraryEditor.formats.ebooksHelp",
  },
];

/** Which formats a books library holds: both, or one of them. */
function BookFormatsField({ form }: { form: LibraryFormController }) {
  const t = useT();
  const labelId = useId();
  const helpId = useId();
  // Both lists are in the server's order.
  const chosen = FORMAT_CHOICES.find(({ formats }) => formats.join() === form.bookFormats.join());
  return (
    <div className="space-y-1.5">
      <Label id={labelId}>{t("web.admin.common.libraryEditor.formats.title")}</Label>
      <RadioGroup.Root
        aria-labelledby={labelId}
        aria-describedby={helpId}
        value={chosen?.label ?? null}
        onValueChange={(label) => {
          const choice = FORMAT_CHOICES.find((candidate) => candidate.label === label);
          if (choice) form.setBookFormats(choice.formats);
        }}
        className="border-border bg-surface relative grid grid-cols-3 gap-1 rounded-xl border p-1"
      >
        {FORMAT_CHOICES.map((choice) => {
          const selected = choice === chosen;
          return (
            <RadioGroup.Item
              key={choice.label}
              value={choice.label}
              className={cn(
                "flex min-h-11 min-w-0 items-center justify-center gap-1.5 rounded-lg px-1.5 py-1 text-[0.8125rem] font-medium transition-colors duration-150 sm:min-h-9.5 sm:gap-2 sm:text-sm",
                selected
                  ? "bg-primary text-primary-foreground"
                  : "text-muted-foreground hover:text-foreground",
              )}
            >
              <choice.icon className="size-3.5 shrink-0 sm:size-4" aria-hidden="true" />
              <span className="min-w-0 break-words">{t(choice.label)}</span>
            </RadioGroup.Item>
          );
        })}
      </RadioGroup.Root>
      <div id={helpId} aria-live="polite" className="space-y-1.5 text-xs leading-relaxed">
        {chosen ? <p className="text-muted-foreground">{t(chosen.help)}</p> : null}
        {form.hidesBookFormat ? (
          <p className="text-warning">{t("web.admin.common.libraryEditor.formats.switchedOff")}</p>
        ) : null}
      </div>
    </div>
  );
}

export function GeneralFields({
  form,
  posterSlot,
}: {
  form: LibraryFormController;
  posterSlot?: ReactNode;
}) {
  const t = useT();
  return (
    <div className="space-y-5">
      <div className="space-y-1.5">
        <Label htmlFor="library-name">{t("web.admin.common.libraryEditor.general.name")}</Label>
        <Input
          id="library-name"
          value={form.name}
          onChange={(e) => form.setName(e.target.value)}
          placeholder={t("web.admin.common.libraryEditor.general.namePlaceholder")}
          aria-invalid={form.errors.name ? true : undefined}
          className="h-11 sm:h-9"
        />
        {form.errors.name ? <p className="text-destructive text-xs">{form.errors.name}</p> : null}
      </div>
      <div className="space-y-1.5">
        <Label>{t("web.admin.common.libraryEditor.general.type")}</Label>
        <div
          className="grid grid-cols-3 gap-2 sm:grid-cols-6"
          role="radiogroup"
          aria-label={t("web.admin.common.libraryEditor.general.typeGroup")}
        >
          {LIBRARY_TYPES.map(({ value, label, icon: Icon }) => {
            const selected = form.type === value;
            return (
              <button
                key={value}
                type="button"
                role="radio"
                aria-checked={selected}
                onClick={() => form.handleTypeChange(value)}
                className={cn(
                  "flex min-w-0 flex-col items-center gap-1.5 rounded-xl border px-2 py-3 transition-colors duration-150",
                  selected
                    ? "border-primary/50 bg-primary/10 text-foreground"
                    : "border-border bg-surface text-muted-foreground hover:bg-surface-hover hover:text-foreground",
                )}
              >
                <Icon
                  className={cn("size-5", selected ? "text-primary" : "text-muted-foreground")}
                />
                <span className="max-w-full text-center text-xs font-medium break-words sm:text-[0.6875rem]">
                  {label}
                </span>
              </button>
            );
          })}
        </div>
        {form.errors.type ? (
          <p role="alert" className="text-destructive text-xs">
            {form.errors.type}
          </p>
        ) : form.library && form.type !== form.library.type ? (
          <p className="text-warning text-xs">
            {t(
              form.crossesBooksType
                ? "web.admin.common.libraryEditor.general.booksTypeWarning"
                : "web.admin.common.libraryEditor.general.typeChangeWarning",
            )}
          </p>
        ) : null}
      </div>
      {form.isBooks ? <BookFormatsField form={form} /> : null}
      <SettingCard
        htmlFor="library-enabled-switch"
        title={t("web.admin.common.libraryEditor.general.enabled")}
        description={t("web.admin.common.libraryEditor.general.enabledDescription")}
      >
        <Switch
          id="library-enabled-switch"
          className={SWITCH_TOUCH_TARGET}
          checked={form.enabled}
          onCheckedChange={form.setEnabled}
        />
      </SettingCard>
      {posterSlot}
    </div>
  );
}

export function FolderFields({ form }: { form: LibraryFormController }) {
  const t = useT();
  const pathIdBase = useId();
  const [browserOpen, setBrowserOpen] = useState(false);
  const browseLabel = t("web.admin.common.libraryEditor.folders.browse");
  const addPathLabel = t("web.admin.common.libraryEditor.folders.addPath");

  return (
    <div className="space-y-3">
      <div className="space-y-2">
        {form.paths.map((path, i) => (
          <div key={i} className="flex items-center gap-1.5">
            <FolderOpen className="text-muted-foreground/60 size-4 shrink-0" />
            <PathAutocompleteInput
              id={`${pathIdBase}-${i}`}
              value={path}
              onValueChange={(value) => form.updatePath(i, value)}
              placeholder={FOLDER_PATH_PLACEHOLDER}
              aria-invalid={form.errors.paths ? true : undefined}
              className="h-11 sm:h-9"
            />
            {form.paths.length > 1 && (
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="text-muted-foreground hover:text-destructive size-11 shrink-0 sm:size-9"
                onClick={() => form.removePath(i)}
                title={t("web.admin.common.libraryEditor.folders.remove")}
                aria-label={t("web.admin.common.libraryEditor.folders.remove")}
                aria-describedby={`${pathIdBase}-${i}`}
              >
                <Trash2 className="size-3.5" />
              </Button>
            )}
          </div>
        ))}
      </div>
      {form.errors.paths ? <p className="text-destructive text-xs">{form.errors.paths}</p> : null}
      <div className="flex flex-wrap gap-1.5">
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-11 flex-1 sm:h-8 sm:flex-none"
          onClick={() => setBrowserOpen(true)}
        >
          <FolderSearch className="me-1 size-3.5" /> {browseLabel}
        </Button>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-11 flex-1 sm:h-8 sm:flex-none"
          onClick={form.addPath}
        >
          <Plus className="me-1 size-3.5" /> {addPathLabel}
        </Button>
      </div>
      <FolderBrowser
        open={browserOpen}
        onOpenChange={setBrowserOpen}
        onSelect={(selected) => {
          form.mergeBrowsedPaths(selected);
          setBrowserOpen(false);
        }}
        existingPaths={form.paths.filter((path) => path.trim())}
      />
    </div>
  );
}

/**
 * The library's real-time monitoring switch and the server's status line for
 * it. It stays out of FolderFields, which the setup wizard also renders, so
 * only the admin library editor fetches the monitoring status.
 */
export function RealtimeMonitoringFields({ form }: { form: LibraryFormController }) {
  const t = useT();
  const { data: status } = useLibraryRealtimeMonitoring();
  const serverOff = status?.server_enabled === false;
  const { library } = form;
  const entry = library
    ? status?.libraries.find((candidate) => candidate.library_id === library.id)
    : undefined;
  // The status describes the saved switch, so an unsaved change hides it
  // rather than contradicting it.
  const hasUnsavedChange = form.realtimeMonitoring !== (library?.realtime_monitoring ?? true);

  let footer: ReactNode = null;
  if (serverOff) {
    footer = (
      <p className="text-muted-foreground text-xs">
        {t("web.admin.common.libraryEditor.monitoring.serverOff", {
          link: (chunks) => (
            <Link
              to={REALTIME_MONITORING_SETTINGS_PATH}
              className="text-foreground font-medium underline underline-offset-2"
            >
              {chunks}
            </Link>
          ),
        })}
      </p>
    );
  } else if (entry && !hasUnsavedChange) {
    footer = (
      <p
        className={cn(
          "text-xs",
          realtimeMonitoringNeedsAttention(entry) ? "text-warning" : "text-muted-foreground",
        )}
      >
        {t("web.admin.common.libraryEditor.monitoringStatus.line", {
          status: realtimeMonitoringStatusText(entry),
        })}
      </p>
    );
  }

  return (
    <SettingCard
      htmlFor="realtime-monitoring-switch"
      title={t("web.admin.common.libraryEditor.monitoring.title")}
      description={t("web.admin.common.libraryEditor.monitoring.description")}
      footer={footer}
    >
      <Switch
        id="realtime-monitoring-switch"
        className={SWITCH_TOUCH_TARGET}
        checked={form.realtimeMonitoring}
        disabled={serverOff}
        onCheckedChange={form.setRealtimeMonitoring}
      />
    </SettingCard>
  );
}

function ProviderLevelSection({
  level,
  items,
  onReorder,
  onToggleEnabled,
}: {
  level: string;
  items: LevelChainItem[];
  onReorder: (items: LevelChainItem[]) => void;
  onToggleEnabled: (index: number) => void;
}) {
  // contentLevelLabel reads the interface language.
  useAppLanguage();
  const t = useT();
  const [collapsed, setCollapsed] = useState(false);

  const moveItem = (index: number, direction: -1 | 1) => {
    const newItems = [...items];
    const target = index + direction;
    if (target < 0 || target >= newItems.length) return;
    [newItems[index], newItems[target]] = [newItems[target]!, newItems[index]!];
    onReorder(newItems);
  };

  return (
    <div className="mb-3">
      <button
        type="button"
        onClick={() => setCollapsed(!collapsed)}
        aria-expanded={!collapsed}
        className="text-primary mb-1.5 flex min-h-11 items-center gap-1.5 text-start text-xs font-semibold tracking-wider uppercase hover:underline sm:min-h-0"
      >
        {collapsed ? <ChevronRight className="h-3 w-3" /> : <ChevronDown className="h-3 w-3" />}
        {contentLevelLabel(level)}
      </button>
      {!collapsed && (
        <div className="flex flex-col gap-1">
          {items.map((item, i) => (
            <div
              key={`${item.plugin_installation_id}:${item.capability_id}`}
              className={cn(
                "flex items-center gap-2 rounded-md border px-2.5 py-0.5 text-sm sm:py-1.5",
                item.enabled
                  ? "border-border bg-muted text-foreground"
                  : "border-border/50 bg-muted/30 text-muted-foreground",
              )}
            >
              <label className="flex min-h-11 min-w-0 flex-1 cursor-pointer items-center gap-2 sm:min-h-0">
                <input
                  type="checkbox"
                  checked={item.enabled}
                  onChange={() => onToggleEnabled(i)}
                  className={CHECKBOX_SIZE}
                  style={{ accentColor: "var(--primary)" }}
                />
                <span className="min-w-0 font-mono text-xs break-all">{item.provider_slug}</span>
              </label>
              <div className="flex gap-0.5">
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="size-11 sm:size-5"
                  disabled={i === 0}
                  onClick={() => moveItem(i, -1)}
                  aria-label={t("web.settings.interface.moveUp", { label: item.provider_slug })}
                >
                  <ArrowUp className="size-4 sm:size-2.5" />
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="size-11 sm:size-5"
                  disabled={i === items.length - 1}
                  onClick={() => moveItem(i, 1)}
                  aria-label={t("web.settings.interface.moveDown", { label: item.provider_slug })}
                >
                  <ArrowDown className="size-4 sm:size-2.5" />
                </Button>
              </div>
              <span className="text-muted-foreground/70 font-mono text-[0.625rem]">{i + 1}</span>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

// The offered sizes, plus a saved size outside them so it stays selected.
function boxSetMinMovieOptions(current: number): number[] {
  return [...new Set<number>([...BOX_SET_MIN_MOVIE_OPTIONS, current])].sort((a, b) => a - b);
}

function BoxSetFields({ form }: { form: LibraryFormController }) {
  const t = useT();
  return (
    <div className="border-border bg-surface rounded-xl border p-3.5">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <Label htmlFor="box-sets-enabled">
            {t("web.admin.common.libraryEditor.boxSets.title")}
          </Label>
          <p className="text-muted-foreground text-xs leading-relaxed">
            {t("web.admin.common.libraryEditor.boxSets.description")}
          </p>
        </div>
        <Switch
          id="box-sets-enabled"
          className={SWITCH_TOUCH_TARGET}
          checked={form.boxSetsEnabled}
          onCheckedChange={form.setBoxSetsEnabled}
        />
      </div>
      {form.boxSetsEnabled && (
        <div className="border-border mt-3 space-y-3 border-t pt-3">
          <div className="space-y-1.5">
            <Label id="box-set-min-movies-label">
              {t("web.admin.common.libraryEditor.boxSets.minMovies")}
            </Label>
            <div
              role="radiogroup"
              aria-labelledby="box-set-min-movies-label"
              className="border-border inline-flex gap-0.5 rounded-full border p-0.5"
            >
              {boxSetMinMovieOptions(form.boxSetMinMovies).map((count) => {
                const selected = form.boxSetMinMovies === count;
                return (
                  <button
                    key={count}
                    type="button"
                    role="radio"
                    aria-checked={selected}
                    onClick={() => form.setBoxSetMinMovies(count)}
                    className={cn(
                      "min-h-11 min-w-11 rounded-full px-3 py-0.5 text-xs font-medium transition-colors sm:min-h-0 sm:min-w-0",
                      selected
                        ? "bg-primary text-primary-foreground"
                        : "text-muted-foreground hover:text-foreground",
                    )}
                  >
                    {numberText(count)}
                  </button>
                );
              })}
            </div>
            <p className="text-muted-foreground text-xs">
              {t("web.admin.common.libraryEditor.boxSets.minMoviesHelp")}
            </p>
          </div>
          <div className="flex items-start justify-between gap-4">
            <div className="min-w-0 space-y-0.5">
              <Label htmlFor="box-sets-in-search">
                {t("web.admin.common.libraryEditor.boxSets.inSearch")}
              </Label>
              <p className="text-muted-foreground text-xs">
                {t("web.admin.common.libraryEditor.boxSets.inSearchHelp")}
              </p>
            </div>
            <Switch
              id="box-sets-in-search"
              className={SWITCH_TOUCH_TARGET}
              checked={form.boxSetsInSearch}
              onCheckedChange={form.setBoxSetsInSearch}
            />
          </div>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.common.libraryEditor.boxSets.lookupNote")}
          </p>
        </div>
      )}
    </div>
  );
}

function EpisodeOrderField({ form }: { form: LibraryFormController }) {
  const t = useT();
  const current = form.episodeOrderProvider;
  const provider = providerLabel(current);
  const fallback = otherProvider(asProvider(current));
  const other = providerLabel(fallback);
  const episodeChain = form.remoteLevelChains["episode"] ?? [];
  const fallbackOn =
    episodeChain.length === 0 ||
    episodeChain.some((item) => item.enabled && item.provider_slug.toLowerCase() === fallback);
  return (
    <div className="border-border bg-surface rounded-xl border p-3.5">
      <div className="min-w-0 space-y-2.5">
        <div className="space-y-1">
          <Label id="episode-order-label">
            {t("web.admin.common.libraryEditor.metadata.episodeOrder")}
          </Label>
          <p className="text-muted-foreground text-xs leading-relaxed">
            {t("web.admin.common.libraryEditor.metadata.episodeOrderHelp")}
          </p>
        </div>
        <div
          role="radiogroup"
          aria-labelledby="episode-order-label"
          className="border-border inline-flex gap-0.5 rounded-full border p-0.5"
        >
          {PROVIDERS.map((option) => {
            const selected = current === option;
            return (
              <button
                key={option}
                type="button"
                role="radio"
                aria-checked={selected}
                onClick={() => form.setEpisodeOrderProvider(option)}
                className={cn(
                  "min-h-11 min-w-16 rounded-full px-3 py-0.5 text-xs font-medium transition-colors sm:min-h-0",
                  selected
                    ? "bg-primary text-primary-foreground"
                    : "text-muted-foreground hover:text-foreground",
                )}
              >
                {providerLabel(option)}
              </button>
            );
          })}
        </div>
        <ul className="text-muted-foreground space-y-1 text-xs leading-relaxed">
          <li>
            {t(
              fallbackOn
                ? "web.admin.common.libraryEditor.metadata.episodeOrderFallback"
                : "web.admin.common.libraryEditor.metadata.episodeOrderNoFallback",
              { provider, other },
            )}
          </li>
          <li>{t("web.admin.common.libraryEditor.metadata.episodeOrderOverride")}</li>
          {form.episodeOrderChanged && (
            <li className="text-foreground">
              {t("web.admin.common.libraryEditor.metadata.episodeOrderChange")}
            </li>
          )}
        </ul>
      </div>
    </div>
  );
}

export function MetadataFields({ form }: { form: LibraryFormController }) {
  const t = useT();
  return (
    <div className="space-y-5">
      <div className="space-y-1.5">
        <Label>{t("web.admin.common.libraryEditor.metadata.language")}</Label>
        <Select value={form.metadataLanguage} onValueChange={form.setMetadataLanguage}>
          <SelectTrigger className="w-full data-[size=default]:h-11 sm:w-64 sm:data-[size=default]:h-9">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {libraryMetadataLanguages().map((lang) => (
              <SelectItem key={lang.code} value={lang.code}>
                {lang.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <p className="text-muted-foreground text-xs">
          {t("web.admin.common.libraryEditor.metadata.languageHelp")}
        </p>
      </div>
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 space-y-0.5">
          <Label htmlFor="auto-translate-metadata">
            {t("web.admin.common.libraryEditor.metadata.autoTranslate")}
          </Label>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.common.libraryEditor.metadata.autoTranslateHelp")}
          </p>
        </div>
        <Switch
          id="auto-translate-metadata"
          className={SWITCH_TOUCH_TARGET}
          checked={form.autoTranslateMetadata}
          onCheckedChange={form.setAutoTranslateMetadata}
        />
      </div>
      {form.library && <LibraryTranslatePanel libraryId={form.library.id} />}
      {form.library && form.settingSupport.episodeOrder && <EpisodeOrderField form={form} />}
      {form.settingSupport.boxSets && <BoxSetFields form={form} />}
      {form.settingSupport.trailers && (
        <div className="space-y-1.5">
          <Label>{t("web.admin.common.libraryEditor.metadata.trailerKinds")}</Label>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.common.libraryEditor.metadata.trailerKindsHelp")}
          </p>
          <div
            className="grid grid-cols-1 gap-1.5 sm:grid-cols-2"
            role="group"
            aria-label={t("web.admin.common.libraryEditor.metadata.trailerKindsGroup")}
          >
            {PROVIDER_TRAILER_KINDS.map((kind) => {
              const checked = form.trailerKinds.includes(kind);
              return (
                <label
                  key={kind}
                  className={cn(
                    "flex min-h-11 cursor-pointer items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm sm:min-h-0",
                    checked
                      ? "border-border bg-muted text-foreground"
                      : "border-border/50 bg-muted/30 text-muted-foreground",
                  )}
                >
                  <input
                    type="checkbox"
                    checked={checked}
                    onChange={() => form.toggleTrailerKind(kind)}
                    className={CHECKBOX_SIZE}
                    style={{ accentColor: "var(--primary)" }}
                  />
                  {extraKindGroupLabel(kind)}
                </label>
              );
            })}
          </div>
        </div>
      )}
      {form.contentLevels.length > 0 && (
        <div className="space-y-1.5">
          <Label>{t("web.admin.common.libraryEditor.metadata.providerPriority")}</Label>
          <p className="text-muted-foreground mb-3 text-xs">
            {t("web.admin.common.libraryEditor.metadata.providerPriorityHelp")}
          </p>
          {form.chainLoading ? (
            <div className="border-border bg-surface text-muted-foreground flex items-center justify-center gap-2 rounded-xl border border-dashed p-4 text-xs">
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              {t("web.admin.common.libraryEditor.metadata.loadingProviders")}
            </div>
          ) : form.hasMetadataProviders ? (
            <>
              {form.hasLocalMetadata && (
                <div className="mb-3">
                  <SettingCard
                    htmlFor="local-metadata-switch"
                    title={t("web.admin.common.libraryEditor.metadata.localMetadata")}
                    description={t(
                      "web.admin.common.libraryEditor.metadata.localMetadataDescription",
                    )}
                  >
                    <Switch
                      id="local-metadata-switch"
                      className={SWITCH_TOUCH_TARGET}
                      checked={form.localMetadataEnabled}
                      onCheckedChange={form.toggleLocalMetadata}
                    />
                  </SettingCard>
                </div>
              )}
              {form.hasRemoteProviders ? (
                form.contentLevels.map((level) => (
                  <ProviderLevelSection
                    key={level}
                    level={level}
                    items={form.remoteLevelChains[level] ?? []}
                    onReorder={(newItems) => form.reorderLevel(level, newItems)}
                    onToggleEnabled={(index) => form.toggleLevelProvider(level, index)}
                  />
                ))
              ) : (
                <p className="border-border bg-surface text-muted-foreground rounded-xl border border-dashed p-4 text-center text-xs">
                  {t("web.admin.common.libraryEditor.metadata.noRemoteProviders")}
                </p>
              )}
            </>
          ) : (
            <p className="border-border bg-surface text-muted-foreground rounded-xl border border-dashed p-4 text-center text-xs">
              {t("web.admin.common.libraryEditor.metadata.noProviders")}
            </p>
          )}
        </div>
      )}
    </div>
  );
}

export function AdvancedFields({
  form,
  chapterThumbnailsSupported,
  trickplaySupported,
  trickplaySidecarsSupported,
}: {
  form: LibraryFormController;
  chapterThumbnailsSupported: boolean;
  /** Undefined when the server does not offer seek previews. */
  trickplaySupported?: boolean;
  /** The server imports sidecar previews and takes trickplay_generate. */
  trickplaySidecarsSupported?: boolean;
}) {
  const t = useT();
  return (
    <div className="space-y-3">
      {form.settingSupport.chapterThumbnails && (
        <SettingCard
          htmlFor="chapter-thumbnails-switch"
          title={t("web.admin.common.libraryEditor.advanced.chapterThumbnails")}
          description={t("web.admin.common.libraryEditor.advanced.chapterThumbnailsDescription")}
          footer={
            !chapterThumbnailsSupported ? (
              <p className="text-warning text-xs">
                {t("web.admin.common.libraryEditor.advanced.chapterThumbnailsUnavailable")}
              </p>
            ) : null
          }
        >
          <Switch
            id="chapter-thumbnails-switch"
            className={SWITCH_TOUCH_TARGET}
            checked={form.chapterThumbnailsEnabled}
            disabled={!chapterThumbnailsSupported}
            onCheckedChange={form.setChapterThumbnailsEnabled}
          />
        </SettingCard>
      )}
      {form.settingSupport.trickplay && trickplaySupported !== undefined && (
        <SettingCard
          htmlFor="trickplay-switch"
          title={t("web.admin.common.libraryEditor.advanced.trickplay")}
          description={t("web.admin.common.libraryEditor.advanced.trickplayDescription")}
          footer={
            !trickplaySupported ? (
              <p className="text-warning text-xs">
                {t("web.admin.common.libraryEditor.advanced.trickplayUnavailable")}
              </p>
            ) : null
          }
        >
          <Switch
            id="trickplay-switch"
            className={SWITCH_TOUCH_TARGET}
            checked={form.trickplayEnabled}
            disabled={!trickplaySupported && !form.trickplayEnabled}
            onCheckedChange={form.setTrickplayEnabled}
          />
        </SettingCard>
      )}
      {form.settingSupport.trickplay && form.trickplayEnabled && trickplaySidecarsSupported && (
        <SettingCard
          htmlFor="trickplay-generate-switch"
          title={t("web.admin.common.libraryEditor.advanced.trickplayGenerate")}
          description={t("web.admin.common.libraryEditor.advanced.trickplayGenerateDescription")}
        >
          <Switch
            id="trickplay-generate-switch"
            className={SWITCH_TOUCH_TARGET}
            checked={form.trickplayGenerate}
            onCheckedChange={form.setTrickplayGenerate}
          />
        </SettingCard>
      )}
      {form.settingSupport.introDetection && (
        <SettingCard
          htmlFor="intro-detection-switch"
          {...markerDetectionCopy(form.settingSupport, t)}
        >
          <Switch
            id="intro-detection-switch"
            className={SWITCH_TOUCH_TARGET}
            checked={form.introDetectionEnabled}
            onCheckedChange={form.setIntroDetectionEnabled}
          />
        </SettingCard>
      )}
    </div>
  );
}

// markerDetectionCopy describes what local marker detection covers in a
// library: movies get best-effort end credits only, episodes get intros and
// credits, and mixed libraries hold both.
function markerDetectionCopy(
  support: {
    creditsOnlyDetection: boolean;
    movieCreditsDetection: boolean;
  },
  t: Translate,
): { title: string; description: string } {
  if (support.creditsOnlyDetection) {
    return {
      title: t("web.admin.common.libraryEditor.advanced.creditsTitle"),
      description: t("web.admin.common.libraryEditor.advanced.creditsDescription"),
    };
  }
  return {
    title: t("web.admin.common.libraryEditor.advanced.introCreditsTitle"),
    description: support.movieCreditsDetection
      ? t("web.admin.common.libraryEditor.advanced.introCreditsMixedDescription")
      : t("web.admin.common.libraryEditor.advanced.introCreditsDescription"),
  };
}
