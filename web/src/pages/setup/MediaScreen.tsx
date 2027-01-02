import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Folder, FolderPlus, Pencil, Plus, Trash2, X } from "lucide-react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { CreateLibraryRequest, Library } from "@/api/types";
import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import FolderBrowser from "@/components/FolderBrowser";
import {
  LIBRARY_TYPES,
  libraryTypeLabel,
  libraryTypeMeta,
} from "@/components/admin/libraries/libraryTypes";
import {
  useLibrarySettings,
  type LibrarySettingsController,
  type LibrarySettingsEdit,
} from "@/components/admin/libraries/useLibrarySettings";
import { PathText } from "@/components/PathText";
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
import {
  createLibrary,
  fetchAdminLibraries,
  fetchFilesystemBrowse,
  fetchLibraryProviders,
  libraryProviderDefaultsQuery,
  useAdminLibraries,
  useDeleteLibrary,
  useSetLibraryProviders,
  useUpdateLibrary,
} from "@/hooks/queries/admin/libraries";
import { useAdminSensitiveStatus, useSaveSetupAnswers } from "@/hooks/queries/admin/settings";
import { adminKeys } from "@/hooks/queries/keys";
import { useMounted } from "@/hooks/useMounted";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { numberText, useAppLanguage, useT } from "@/i18n";
import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";
import { languageOptions } from "@/player/utils/languageNames";

import {
  changedFolders,
  changedSettings,
  foldersOverlap,
  metadataLanguageFor,
  missingSettings,
  parentFolder,
  requestedMetadataLanguage,
  sameFolders,
} from "./mediaFolders";
import { LibrarySettings } from "./LibrarySettings";
import { LtrPath } from "./LtrPath";
import { MediaLanguages } from "./MediaLanguages";
import { METADATA_LANGUAGE_KEYS } from "./questionKeys";
import {
  SetupForm,
  SetupHeading,
  SetupLoading,
  SetupNews,
  SetupPage,
  SetupProblem,
} from "./SetupFrame";
import { S3Dialog } from "./S3Dialog";
import { S3_SETUP_KEYS } from "./s3Setup";
import { useWatchedLibraries } from "./useFolderWatch";
import { useMediaRoot } from "./useMediaRoot";
import { useStorageReady } from "./useStorageReady";

/** A library being made, or one being changed. */
interface LibraryDraft {
  /** The library as it was when its editor opened, for one that exists already. */
  was?: Library;
  type: string;
  /** Undefined until someone types one: a new library is called after its type. */
  name?: string;
  paths: string[];
  settings: LibrarySettingsEdit;
}

const NEW_LIBRARY: LibraryDraft = { type: "", paths: [], settings: {} };

interface DraftErrors {
  type?: string;
  name?: string;
  /** About the folders together, or what the server said about the library. */
  folders?: ReactNode;
  form?: ReactNode;
  /** By folder. */
  paths?: Record<string, ReactNode>;
}

function foldersExcept(libraries: Library[], id: number | undefined): string[] {
  return libraries.filter((library) => library.id !== id).flatMap((library) => library.paths);
}

export function MediaScreen({ onDone }: { onDone: () => void }) {
  const t = useT();
  const appLanguage = useAppLanguage();
  const queryClient = useQueryClient();
  const root = useMediaRoot();
  const libraries = useAdminLibraries();
  const storage = useStorageReady();
  const deleteLibrary = useDeleteLibrary();
  const updateLibrary = useUpdateLibrary();
  const languageForm = useSettingsForm({ keys: METADATA_LANGUAGE_KEYS });
  const saveSetupAnswers = useSaveSetupAnswers();

  // Null once someone closes the editor, or adds the library in it.
  const [openDraft, setOpenDraft] = useState<LibraryDraft | null | undefined>();
  const [errors, setErrors] = useState<DraftErrors>({});
  const [busy, setBusy] = useState(false);
  // Set at once, so a second press before the next render adds nothing twice.
  const saving = useRef(false);
  const mounted = useMounted();
  const [browsing, setBrowsing] = useState(false);
  // Where the folder browser was last used, as folders tend to sit together.
  const [lastFolder, setLastFolder] = useState<string>();
  const [removing, setRemoving] = useState<Library | null>(null);
  const [s3Open, setS3Open] = useState(false);
  const listHeading = useRef<HTMLHeadingElement>(null);
  const [closedCount, setClosedCount] = useState(0);

  const languages = useMemo(
    // The names follow the interface language.
    () => languageOptions().filter((option) => /^[a-z]{2}$/.test(option.code)),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- appLanguage re-names the options
    [appLanguage],
  );
  const [chosenLanguage, setChosenLanguage] = useState<string>();
  const language =
    chosenLanguage ??
    metadataLanguageFor(
      appLanguage,
      languages.map((option) => option.code),
    );

  // The editor goes away with the button that closed it; the list is what's left.
  useEffect(() => {
    if (closedCount > 0) listHeading.current?.focus();
  }, [closedCount]);

  // Deleting turns a library off at once and removes it a little later. One on
  // its way out isn't listed, and its folders can be used again.
  const added = (libraries.data ?? []).filter((library) => library.enabled);
  const watched = useWatchedLibraries(added);
  // A library someone else deleted meanwhile takes its editor with it.
  const editedGone =
    openDraft?.was !== undefined && !added.some((library) => library.id === openDraft.was?.id);
  // With no library yet, the first one is already open to fill in.
  const draft = (editedGone ? null : openDraft) ?? (added.length === 0 ? NEW_LIBRARY : null);

  // Called after its type, unless a library has that name already.
  const typeName = draft?.type ? libraryTypeLabel(draft.type) : "";
  const suggestedName = added.some((library) => library.name === typeName) ? "" : typeName;
  const name = draft?.name ?? suggestedName;

  const isNew = draft !== null && draft.was === undefined;
  const settings = useLibrarySettings({
    library: draft?.was ?? null,
    type: draft?.type ?? "",
    edit: isNew ? { ...draft.settings, metadataLanguage: language } : (draft?.settings ?? {}),
    onEdit: (edit) => change({ settings: edit }),
  });
  const setProviders = useSetLibraryProviders();
  const providers = useQuery({
    ...libraryProviderDefaultsQuery(draft?.type ?? ""),
    enabled: isNew && draft.type !== "",
  });
  // Local metadata files alone give a library no posters or descriptions.
  const noProviders =
    isNew &&
    draft.type !== "" &&
    providers.data !== undefined &&
    !Object.values(providers.data.levels).some((level) =>
      level.some((entry) => entry.enabled && !entry.local),
    );

  function open(next: LibraryDraft | null) {
    setOpenDraft(next);
    setErrors({});
    if (next === null) setClosedCount((count) => count + 1);
  }

  function change(patch: Partial<LibraryDraft>) {
    if (draft) setOpenDraft({ ...draft, ...patch });
  }

  // The folders of every other library.
  const takenPaths = foldersExcept(added, draft?.was?.id);

  function overlapText(other: string): ReactNode {
    return t("web.setup.media.overlaps", { path: <LtrPath path={other} /> });
  }

  function addFolders(paths: string[]) {
    if (!draft) return;
    const next = [...draft.paths];
    let refused: ReactNode;
    for (const path of paths) {
      // A folder in or around another one would list its files twice.
      const other = [...next, ...takenPaths].find((entry) => foldersOverlap(entry, path));
      if (other === undefined) next.push(path);
      else refused = overlapText(other);
    }
    change({ paths: next });
    setErrors((prev) => ({ ...prev, folders: refused }));
    const last = paths.at(-1);
    if (last) setLastFolder(parentFolder(last));
  }

  function removeFolder(path: string) {
    if (!draft) return;
    change({ paths: draft.paths.filter((entry) => entry !== path) });
    setErrors((prev) => ({ ...prev, folders: undefined }));
  }

  /** The folders Silo can't open. One would scan as empty, and nothing else says so. */
  async function unreadableFolders(paths: string[]): Promise<Record<string, ReactNode>> {
    const problems = await Promise.all(
      paths.map(async (path) => {
        try {
          await fetchFilesystemBrowse(path);
          return null;
        } catch (err) {
          const message =
            err instanceof V2ProblemError && err.status === 400
              ? t("web.setup.media.folderUnreadable")
              : v2ErrorText(err, t("web.setup.media.addFailed"));
          return [path, message] as const;
        }
      }),
    );
    return Object.fromEntries(problems.filter((problem) => problem !== null));
  }

  async function saveSettings(id: number, body: Partial<CreateLibraryRequest>) {
    if (Object.keys(body).length > 0) await updateLibrary.mutateAsync({ id, body });
    if (!settings.providersBody) return;
    const now = await fetchLibraryProviders(id);
    await setProviders.mutateAsync({ id, body: settings.providersBodyOver(now) });
  }

  /**
   * Adds or changes the library, going by the libraries there are now: another
   * admin may have changed them since this page read them. Resolves to what
   * went wrong, or null once it's saved.
   */
  async function store(
    library: LibraryDraft,
    profileContext: ProfileRequestContextSnapshot,
    current: () => boolean,
  ): Promise<DraftErrors | null> {
    const wasId = library.was?.id;
    const now = (await fetchAdminLibraries()).filter((entry) => entry.enabled);
    const before = now.find((entry) => entry.id === wasId);
    // The refreshed list shows that it's gone.
    if (library.was && !before) return {};

    const request: CreateLibraryRequest = {
      name: name.trim(),
      paths: library.paths,
      type: library.type,
      ...settings.settingsBody(),
      ...(settings.providersBody ? { providers: settings.providersBody } : {}),
    };
    const isOurs = (entry: Library) =>
      entry.name === request.name &&
      entry.type === request.type &&
      entry.metadata_language === requestedMetadataLanguage(request) &&
      sameFolders(entry.paths, request.paths);
    // Added by an earlier try whose answer was lost. What was changed since
    // still has to be saved.
    const recovered = library.was ? undefined : now.find(isOurs);
    if (recovered) {
      await saveSettings(recovered.id, missingSettings(recovered, settings.settingsBody()));
      return null;
    }

    const paths =
      library.was && before
        ? changedFolders(library.was.paths, library.paths, before.paths)
        : library.paths;
    if (paths.length === 0) {
      return { folders: t("web.admin.common.libraryEditor.errors.pathsRequired") };
    }
    const taken = foldersExcept(now, wasId);
    const kept = before?.paths ?? [];
    const overlaps = paths
      .filter((path) => !kept.includes(path))
      .flatMap((path) => {
        const other = [...taken, ...paths.filter((entry) => entry !== path)].find((entry) =>
          foldersOverlap(entry, path),
        );
        return other === undefined ? [] : [[path, overlapText(other)] as const];
      });
    if (overlaps.length > 0) return { paths: Object.fromEntries(overlaps) };
    if (!current()) return {};

    if (library.was && before) {
      // Only what was changed here, so nobody else's change is undone.
      const body = {
        ...(request.name === library.was.name ? {} : { name: request.name }),
        ...(sameFolders(paths, before.paths) ? {} : { paths }),
        ...changedSettings(library.was, settings.settingsBody()),
      };
      await saveSettings(before.id, body);
      return null;
    }
    try {
      await createLibrary(request, profileContext);
    } catch (err) {
      // The answer can be lost after the library was added.
      const after = await fetchAdminLibraries().catch(() => []);
      if (!after.some((entry) => entry.enabled && isOurs(entry))) {
        // Kept, as a list that shows it later would take the suggested name
        // away, and trying again finds it by that name.
        setOpenDraft({ ...library, name: request.name });
        throw err;
      }
    }
    return null;
  }

  async function saveLanguageSettings(current: () => boolean) {
    const dirty = Object.fromEntries(
      languageForm.dirtyKeys.map((key) => [key, languageForm.getValue(key)]),
    );
    if (Object.keys(dirty).length === 0) return;
    const saved = await saveSetupAnswers(dirty);
    if (current() && saved.current) languageForm.discard();
  }

  /** Saves any staged server-wide language choices before moving on. */
  async function leave() {
    const profileContext = captureProfileRequestContext();
    if (saving.current) return;
    if (languageForm.dirtyKeys.length === 0) {
      onDone();
      return;
    }
    if (!profileContext) return;
    saving.current = true;
    setBusy(true);
    setErrors((prev) => ({ ...prev, form: undefined }));
    const current = () => mounted.current && isCapturedProfileAuthorityActive(profileContext);
    let ok = false;
    try {
      await saveLanguageSettings(current);
      ok = true;
    } catch (err) {
      if (current()) {
        setErrors((prev) => ({
          ...prev,
          form: v2ErrorText(err, t("web.setup.choices.saveFailed")),
        }));
      }
    }
    saving.current = false;
    if (!current()) return;
    setBusy(false);
    if (ok) onDone();
  }

  async function save() {
    const profileContext = captureProfileRequestContext();
    if (saving.current || !draft || !canAdd || !profileContext) return;
    const missing: DraftErrors = {
      type: draft.type === "" ? t("web.setup.media.typeRequired") : undefined,
      name:
        name.trim() === "" ? t("web.admin.common.libraryEditor.errors.nameRequired") : undefined,
      folders:
        draft.paths.length === 0
          ? t("web.admin.common.libraryEditor.errors.pathsRequired")
          : undefined,
    };
    setErrors(missing);
    if (missing.type || missing.name || missing.folders) return;

    saving.current = true;
    setBusy(true);
    // Someone who left meanwhile didn't ask for the library.
    const current = () => mounted.current && isCapturedProfileAuthorityActive(profileContext);
    // One it has already may be offline, or changed by now; that's no reason to
    // refuse a new name.
    const had = draft.was?.paths ?? [];
    const unreadable = await unreadableFolders(draft.paths.filter((path) => !had.includes(path)));
    // What went wrong, or null once it's saved.
    let failed: DraftErrors | null = {};
    if (Object.keys(unreadable).length > 0) {
      failed = { paths: unreadable };
    } else if ((await storage.stillReady()) && current()) {
      // New folders are scanned at once, so server-wide metadata languages have
      // to be saved before the library is created.
      try {
        await saveLanguageSettings(current);
        if (current()) failed = await store(draft, profileContext, current);
      } catch (err) {
        failed = { form: v2ErrorText(err, t("web.setup.media.addFailed")) };
      }
    }
    await queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    saving.current = false;
    if (!current()) return;
    setBusy(false);
    if (failed === null) open(null);
    else setErrors(failed);
  }

  const canAdd = storage.state === "ready" && libraries.data !== undefined;

  // Without the list a folder already in a library could be added again.
  if (!libraries.data) {
    if (!libraries.isError) return <SetupLoading />;
    return (
      <SetupProblem
        step="media"
        title={t("web.setup.media.librariesFailed")}
        onRetry={() => void libraries.refetch()}
      />
    );
  }

  // The logo's bar has room for three lines.
  const names = added.map((library) =>
    library.id === draft?.was?.id ? name.trim() : library.name,
  );
  if (isNew) names.push(name.trim());
  const shown = names.filter(Boolean);
  const words =
    shown.length > 3 ? [...shown.slice(0, 2), `+${numberText(shown.length - 2)}`] : shown;

  let actions;
  if (draft) {
    let saveText = t(isNew ? "web.setup.library.add" : "web.setup.library.saveChanges");
    if (busy) {
      saveText = t(isNew ? "web.setup.media.adding" : "web.setup.wizard.saving");
    }
    actions = (
      <>
        <Button type="submit" size="lg" disabled={busy || !canAdd}>
          {saveText}
        </Button>
        <Button
          type="button"
          size="lg"
          variant="ghost"
          onClick={() => (added.length > 0 ? open(null) : void leave())}
          disabled={busy}
        >
          {added.length > 0 ? t("common.cancel") : t("web.setup.media.later")}
        </Button>
      </>
    );
  } else {
    actions = (
      <Button type="button" size="lg" disabled={busy} onClick={() => void leave()}>
        {t("web.ui.continue")}
      </Button>
    );
  }

  const mediaRoot =
    root.data?.state === "found" || root.data?.state === "empty" ? root.data.path : undefined;

  return (
    <SetupPage step="media" words={words} progress={Math.min(1, shown.length / 2)}>
      <SetupHeading title={t("web.setup.media.title")} lede={t("web.setup.media.librariesLede")} />
      <SetupForm busy={busy} onSubmit={() => void save()} actions={actions}>
        {added.length > 0 ? (
          <section aria-labelledby="setup-added">
            <h2 id="setup-added" ref={listHeading} tabIndex={-1} className="setup-subheading">
              {t("web.setup.library.listTitle")}
            </h2>
            <ul className="setup-list">
              {added.map((library) =>
                library.id === draft?.was?.id ? null : (
                  <AddedLibrary
                    key={library.id}
                    library={library}
                    // One at a time, so a half-made library isn't dropped.
                    canEdit={draft === null}
                    watched={watched.get(library.id)}
                    onEdit={() =>
                      open({
                        was: library,
                        type: library.type,
                        name: library.name,
                        paths: library.paths,
                        settings: {},
                      })
                    }
                    onDelete={() => setRemoving(library)}
                  />
                ),
              )}
            </ul>
          </section>
        ) : null}

        {draft ? (
          <LibraryEditor
            draft={draft}
            name={name}
            errors={errors}
            busy={busy}
            titled={added.length > 0}
            onChange={(patch) => {
              // Another type has other providers.
              change(
                patch.type === undefined
                  ? patch
                  : {
                      ...patch,
                      settings: {
                        ...draft.settings,
                        levelChains: undefined,
                        localMetadata: undefined,
                      },
                    },
              );
              setErrors((prev) => ({
                ...prev,
                ...(patch.type === undefined ? {} : { type: undefined, name: undefined }),
                ...(patch.name === undefined ? {} : { name: undefined }),
              }));
            }}
            onAddFolders={() => setBrowsing(true)}
            onRemoveFolder={removeFolder}
            settings={settings}
            languages={languages}
            onLanguage={setChosenLanguage}
          >
            {draft.paths.length === 0 ? (
              <RootNotice root={root} onUseRoot={(path) => addFolders([path])} />
            ) : null}
          </LibraryEditor>
        ) : (
          <Button
            type="button"
            variant="outline"
            className="self-start"
            onClick={() => open(NEW_LIBRARY)}
          >
            <Plus /> {t("web.setup.library.addAnother")}
          </Button>
        )}

        {noProviders ? (
          <div className="setup-notice" data-tone="warn" role="status">
            <p>{t("web.setup.media.metadataMissing")}</p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className={SETTINGS_BUTTON}
              disabled={providers.isFetching}
              onClick={() => void providers.refetch()}
            >
              {t("web.setup.media.checkAgain")}
            </Button>
          </div>
        ) : null}

        {errors.form ? (
          <p role="alert" className="text-destructive text-sm">
            {errors.form}
          </p>
        ) : null}
        <MediaLanguages form={languageForm} disabled={busy} />
        <StorageNotice storage={storage} onUseS3={() => setS3Open(true)} />
      </SetupForm>

      {/* Outside the form above, which would hear this one being sent. */}
      <S3Dialog
        open={s3Open}
        onOpenChange={setS3Open}
        onSaved={() => {
          setS3Open(false);
          storage.restart();
        }}
      />

      {/* Mounted when opened: it takes its first folder once. */}
      {browsing && draft ? (
        <FolderBrowser
          open
          onOpenChange={setBrowsing}
          initialPath={lastFolder ?? mediaRoot}
          onSelect={(paths) => {
            addFolders(paths);
            setBrowsing(false);
          }}
          existingPaths={[...draft.paths, ...takenPaths]}
        />
      ) : null}
      <ConfirmDialog
        open={removing !== null}
        onOpenChange={(open) => {
          if (!open) setRemoving(null);
        }}
        title={
          removing
            ? t("web.setup.library.deleteTitle", { name: removing.name })
            : t("web.setup.library.deleteTitleGeneric")
        }
        description={t("web.setup.library.deleteDescription")}
        confirmLabel={t("web.setup.library.deleteConfirm")}
        variant="destructive"
        isPending={deleteLibrary.isPending}
        onConfirm={() => {
          if (!removing) return;
          deleteLibrary.mutate(removing.id, { onSuccess: () => setRemoving(null) });
        }}
      />
    </SetupPage>
  );
}

/** A library that exists, with every folder in it. */
function AddedLibrary({
  library,
  canEdit,
  watched,
  onEdit,
  onDelete,
}: {
  library: Library;
  canEdit: boolean;
  /** Left out until the server says, and when watching is off. */
  watched: boolean | undefined;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const t = useT();
  const meta = libraryTypeMeta(library.type);
  return (
    <li className="setup-library">
      <meta.icon className="text-muted-foreground size-5" aria-hidden="true" />
      <div className="min-w-0 flex-1">
        <p dir="auto" className="align-with-page truncate font-medium">
          {library.name}
        </p>
        {library.paths.map((path) => (
          <p key={path} dir="ltr" className="setup-path align-with-page">
            <PathText path={path} />
          </p>
        ))}
        {watched === undefined ? null : (
          <p className="setup-watched" data-working={watched}>
            {t(watched ? "web.setup.library.watched" : "web.setup.library.notWatched")}
          </p>
        )}
      </div>
      {canEdit ? (
        <Button
          type="button"
          variant="ghost"
          size="icon"
          aria-label={t("web.setup.library.editLabel", { name: library.name })}
          onClick={onEdit}
        >
          <Pencil />
        </Button>
      ) : null}
      <Button
        type="button"
        variant="ghost"
        size="icon"
        aria-label={t("web.setup.library.deleteLabel", { name: library.name })}
        onClick={onDelete}
      >
        <Trash2 />
      </Button>
    </li>
  );
}

/** A library's type, name and folders. The type of one that exists stays: its files were read by it. */
function LibraryEditor({
  draft,
  name,
  errors,
  busy,
  titled,
  onChange,
  onAddFolders,
  onRemoveFolder,
  settings,
  languages,
  onLanguage,
  children,
}: {
  draft: LibraryDraft;
  name: string;
  errors: DraftErrors;
  busy: boolean;
  /** Under a list of libraries the fields need a heading of their own. */
  titled: boolean;
  onChange: (patch: Partial<LibraryDraft>) => void;
  onAddFolders: () => void;
  onRemoveFolder: (path: string) => void;
  settings: LibrarySettingsController;
  languages: ReturnType<typeof languageOptions>;
  onLanguage: (code: string) => void;
  /** Shown in place of the folders while there are none. */
  children: ReactNode;
}) {
  const t = useT();
  const id = useId();
  const isNew = draft.was === undefined;
  const heading = useRef<HTMLHeadingElement>(null);
  // Opened with a button that is gone now.
  useEffect(() => heading.current?.focus(), []);
  return (
    <section className="setup-editor" aria-labelledby={titled ? `${id}-title` : undefined}>
      {titled ? (
        <h2 id={`${id}-title`} ref={heading} tabIndex={-1} className="setup-subheading">
          {isNew ? t("web.setup.library.newTitle") : t("web.setup.library.editLabel", { name })}
        </h2>
      ) : (
        <h2 className="sr-only">{t("web.setup.library.newTitle")}</h2>
      )}

      {isNew ? (
        <div className="setup-field">
          <p id={`${id}-type`} className="setup-label">
            {t("web.admin.common.libraryEditor.general.type")}
          </p>
          <div
            role="radiogroup"
            aria-labelledby={`${id}-type`}
            aria-invalid={errors.type ? true : undefined}
            aria-describedby={errors.type ? `${id}-type-error` : undefined}
            className="setup-types"
          >
            {LIBRARY_TYPES.map(({ value, label, icon: Icon }) => (
              <label key={value} className="setup-type">
                <input
                  type="radio"
                  name={`${id}-type`}
                  value={value}
                  checked={draft.type === value}
                  onChange={() => onChange({ type: value })}
                />
                <Icon className="size-5" aria-hidden="true" />
                {label}
              </label>
            ))}
          </div>
          {errors.type ? (
            <p id={`${id}-type-error`} role="alert" className="text-destructive text-xs">
              {errors.type}
            </p>
          ) : null}
        </div>
      ) : null}

      <div className="setup-field">
        <Label htmlFor={`${id}-name`}>{t("web.admin.common.libraryEditor.general.name")}</Label>
        <Input
          id={`${id}-name`}
          dir="auto"
          value={name}
          placeholder={t("web.admin.common.libraryEditor.general.namePlaceholder")}
          aria-invalid={errors.name ? true : undefined}
          aria-describedby={errors.name ? `${id}-name-error` : undefined}
          onChange={(event) => onChange({ name: event.target.value })}
        />
        {errors.name ? (
          <p id={`${id}-name-error`} role="alert" className="text-destructive text-xs">
            {errors.name}
          </p>
        ) : null}
      </div>

      <div className="setup-field" role="group" aria-labelledby={`${id}-folders`}>
        <div>
          <p id={`${id}-folders`} className="setup-label">
            {t("web.setup.library.folders")}
          </p>
          <p className="setup-note">{t("web.setup.media.foldersHint")}</p>
        </div>
        {draft.paths.length > 0 ? (
          <ul className="setup-list">
            {draft.paths.map((path, index) => (
              <li key={path} className="setup-folder">
                <Folder className="text-muted-foreground size-4" aria-hidden="true" />
                <p
                  id={`${id}-path-${index}`}
                  dir="ltr"
                  className="align-with-page min-w-0 text-sm wrap-anywhere"
                >
                  <PathText path={path} />
                </p>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label={t("web.admin.common.libraryEditor.folders.remove")}
                  aria-describedby={`${id}-path-${index}`}
                  onClick={() => onRemoveFolder(path)}
                >
                  <X />
                </Button>
                {errors.paths?.[path] ? (
                  <p role="alert" className="setup-folder-error">
                    {errors.paths[path]}
                  </p>
                ) : null}
              </li>
            ))}
          </ul>
        ) : (
          children
        )}
        <Button
          type="button"
          variant="outline"
          className="justify-self-start"
          disabled={busy}
          aria-describedby={errors.folders ? `${id}-folders-error` : undefined}
          onClick={onAddFolders}
        >
          <FolderPlus /> {t("web.setup.media.addFolders")}
        </Button>
        {errors.folders ? (
          <p id={`${id}-folders-error`} role="alert" className="text-destructive text-xs">
            {errors.folders}
          </p>
        ) : null}
      </div>

      {isNew ? (
        <div className="setup-language">
          <div>
            <Label htmlFor="setup-language">{t("web.setup.media.language")}</Label>
            <p id="setup-language-hint" className="setup-note">
              {t("web.setup.media.languageHint")}
            </p>
          </div>
          <Select value={settings.metadataLanguage} onValueChange={onLanguage} disabled={busy}>
            <SelectTrigger
              id="setup-language"
              aria-describedby="setup-language-hint"
              className="w-full sm:w-48"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {languages.map((option) => (
                <SelectItem key={option.code} value={option.code}>
                  {option.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      ) : null}

      {draft.type === "" ? null : (
        <LibrarySettings id={id} settings={settings} paths={draft.paths} isNew={isNew} />
      )}
    </section>
  );
}

/** Says when the server's media folder is missing, closed or empty. */
function RootNotice({
  root,
  onUseRoot,
}: {
  root: ReturnType<typeof useMediaRoot>;
  onUseRoot: (path: string) => void;
}) {
  const t = useT();
  if (root.isPending || root.data?.state === "found") return null;
  const checkAgain = (
    <Button
      type="button"
      size="sm"
      variant="outline"
      className={SETTINGS_BUTTON}
      disabled={root.isFetching}
      onClick={() => void root.refetch()}
    >
      {t("web.setup.media.checkAgain")}
    </Button>
  );
  if (root.isError) {
    return (
      <div className="setup-notice" data-tone="warn" role="alert">
        <p>{t("web.setup.media.loadFailed")}</p>
        {checkAgain}
      </div>
    );
  }

  let title: ReactNode;
  let body: string;
  if (root.data.state === "missing") {
    title = t("web.setup.media.missingTitle");
    body = t("web.setup.media.missingBody");
  } else {
    const path = <LtrPath path={root.data.path} />;
    const unreadable = root.data.state === "unreadable";
    title = unreadable
      ? t("web.setup.media.unreadableTitle", { path })
      : t("web.setup.media.emptyTitle", { path });
    body = unreadable ? t("web.setup.media.unreadableBody") : t("web.setup.media.emptyBody");
  }
  const emptyRoot = root.data.state === "empty" ? root.data.path : null;
  return (
    <div className="setup-notice" role="status">
      <h2>{title}</h2>
      <p>{body}</p>
      <div className="flex flex-wrap gap-2">
        {emptyRoot ? (
          <Button type="button" size="sm" onClick={() => onUseRoot(emptyRoot)}>
            {t("web.setup.media.useRoot", { path: <LtrPath path={emptyRoot} /> })}
          </Button>
        ) : null}
        {checkAgain}
      </div>
    </div>
  );
}

function StorageNotice({
  storage,
  onUseS3,
}: {
  storage: ReturnType<typeof useStorageReady>;
  onUseS3: () => void;
}) {
  const t = useT();
  const { data: sensitive } = useAdminSensitiveStatus();
  // The server refuses a change to what its environment sets, or to where
  // files already are.
  const fixed =
    storage.privateLocked || S3_SETUP_KEYS.some((key) => sensitive?.managed_by_env_vars?.[key]);
  switch (storage.state) {
    case "loading":
      return null;
    case "unknown":
      return (
        <div className="setup-notice" data-tone="warn" role="alert">
          <p>{t("web.setup.media.storageUnknown")}</p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            className={SETTINGS_BUTTON}
            onClick={storage.retry}
          >
            {t("web.setup.media.checkAgain")}
          </Button>
        </div>
      );
    case "restart":
      return (
        <div className="setup-notice" data-tone="warn" role="status">
          <h2>{t("web.setup.media.storageRestartTitle")}</h2>
          <p>{t("web.setup.media.storageRestartBody")}</p>
          <Button type="button" size="sm" onClick={storage.restart}>
            {t("web.setup.media.restart")}
          </Button>
        </div>
      );
    case "restarting":
      return (
        <SetupNews
          title={t("web.setup.storage.applyingTitle")}
          body={t("web.setup.storage.applyingBody")}
        />
      );
    case "slow":
      return (
        <SetupNews
          tone="warn"
          title={t("web.setup.storage.restartSlowTitle")}
          body={t("web.setup.storage.restartSlowBody")}
        >
          <Button
            type="button"
            size="sm"
            variant="outline"
            className={SETTINGS_BUTTON}
            onClick={storage.stopWaiting}
          >
            {t("web.setup.media.checkAgain")}
          </Button>
        </SetupNews>
      );
    case "ready":
      // Once files are stored, moving them is the storage page's job.
      if (storage.locked) return null;
      return (
        <p className="setup-note">
          {storage.backend === "s3"
            ? t("web.setup.media.storageS3")
            : t("web.setup.media.storageLocal", {
                link: (chunks) =>
                  fixed ? null : (
                    <button
                      type="button"
                      className="text-foreground underline underline-offset-2"
                      onClick={onUseS3}
                    >
                      {chunks}
                    </button>
                  ),
              })}
        </p>
      );
  }
}
