import { useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Folder, FolderSearch, Trash2 } from "lucide-react";
import { useQueries, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { Library } from "@/api/types";
import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import FolderBrowser from "@/components/FolderBrowser";
import { LIBRARY_TYPES, libraryTypeMeta } from "@/components/admin/libraries/libraryTypes";
import { PathText } from "@/components/PathText";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import {
  createLibrary,
  fetchAdminLibraries,
  fetchFilesystemBrowse,
  libraryProviderDefaultsQuery,
  useAdminLibraries,
  useDeleteLibrary,
} from "@/hooks/queries/admin/libraries";
import { adminKeys } from "@/hooks/queries/keys";
import { useMounted } from "@/hooks/useMounted";
import { numberText, useAppLanguage, useT } from "@/i18n";
import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";
import { languageOptions } from "@/player/utils/languageNames";

import {
  folderName,
  foldersOverlap,
  libraryNameForFolder,
  libraryRequest,
  metadataLanguageFor,
  sortFolders,
  typeForFolder,
  withoutAddedFolders,
} from "./mediaFolders";
import { SetupForm, SetupHeading, SetupPage, SetupProblem } from "./SetupFrame";
import { useMediaRoot } from "./useMediaRoot";
import { useStorageReady } from "./useStorageReady";

/** A path inside a sentence, which stays left to right in every language. */
function LtrPath({ path }: { path: string }) {
  return (
    <span dir="ltr">
      <PathText path={path} />
    </span>
  );
}

interface FolderDraft {
  checked: boolean;
  name: string;
  type: string;
}

function draftFor(path: string, checked: boolean): FolderDraft {
  return { checked, name: libraryNameForFolder(path), type: typeForFolder(path) };
}

export function MediaScreen({ onDone }: { onDone: () => void }) {
  const t = useT();
  const appLanguage = useAppLanguage();
  const queryClient = useQueryClient();
  const root = useMediaRoot();
  const libraries = useAdminLibraries();
  const storage = useStorageReady();
  const deleteLibrary = useDeleteLibrary();

  // What the admin changed, by folder; a folder left alone keeps its suggestion.
  const [drafts, setDrafts] = useState<Record<string, FolderDraft>>({});
  // Folders picked in the browser, beside the ones found.
  const [picked, setPicked] = useState<string[]>([]);
  const [errors, setErrors] = useState<Record<string, ReactNode>>({});
  // Folders whose library exists although the list may not say so yet.
  const [created, setCreated] = useState<string[]>([]);
  const [pickProblem, setPickProblem] = useState<ReactNode>(null);
  const [busy, setBusy] = useState(false);
  // Set at once, so a second press before the next render adds nothing twice.
  const adding = useRef(false);
  const mounted = useMounted();
  const [browsing, setBrowsing] = useState(false);
  const [removing, setRemoving] = useState<Library | null>(null);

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

  // Deleting turns a library off at once and removes it a little later. One on
  // its way out isn't added, and its folder can be chosen again.
  const added = (libraries.data ?? []).filter((library) => library.enabled);
  const found = root.data?.state === "found" ? root.data.folders : [];
  const taken = [...added.flatMap((library) => library.paths), ...created];
  const folders = withoutAddedFolders([...new Set([...picked, ...sortFolders(found)])], taken);
  const draftOf = (path: string) => drafts[path] ?? draftFor(path, typeForFolder(path) !== "");
  const chosen = folders.filter((path) => draftOf(path).checked);

  // The chosen types no online provider answers for. Local metadata files
  // alone give a library no posters or descriptions.
  const types = [...new Set(chosen.map((path) => draftOf(path).type).filter(Boolean))];
  const providers = useQueries({ queries: types.map(libraryProviderDefaultsQuery) });
  const noProviders = providers.some(
    ({ data }) =>
      data !== undefined &&
      !Object.values(data.levels).some((level) =>
        level.some((entry) => entry.enabled && !entry.local),
      ),
  );

  function change(path: string, patch: Partial<FolderDraft>) {
    setDrafts((prev) => ({ ...prev, [path]: { ...draftOf(path), ...patch } }));
    setErrors((prev) => {
      if (!prev[path]) return prev;
      const { [path]: _cleared, ...rest } = prev;
      return rest;
    });
  }

  function overlapText(path: string): ReactNode {
    return t("web.setup.media.overlaps", { path: <LtrPath path={path} /> });
  }

  function pick(paths: string[]) {
    // A folder in or around a library is one Silo has already.
    const free = withoutAddedFolders(paths, taken);
    const refused = paths.find((path) => !free.includes(path));
    const library = refused && taken.find((path) => foldersOverlap(path, refused));
    setPickProblem(library ? overlapText(library) : null);
    setPicked((prev) => [...new Set([...prev, ...free])]);
    setDrafts((prev) => ({
      ...prev,
      ...Object.fromEntries(free.map((path) => [path, { ...draftOf(path), checked: true }])),
    }));
  }

  function problemWith(path: string): ReactNode {
    const draft = draftOf(path);
    if (draft.type === "") return t("web.setup.media.typeMissing");
    if (draft.name.trim() === "") return t("web.setup.media.nameMissing");
    const other = chosen.find((entry) => entry !== path && foldersOverlap(entry, path));
    return other ? overlapText(other) : null;
  }

  /** Adds one library; resolves to what went wrong, or null once it exists. */
  async function addFolder(
    path: string,
    profileContext: ProfileRequestContextSnapshot,
    current: () => boolean,
  ): Promise<ReactNode> {
    try {
      // Creating a library doesn't check its folder, and one Silo can't read
      // would scan as empty.
      await fetchFilesystemBrowse(path);
    } catch (err) {
      return err instanceof V2ProblemError && err.status === 400
        ? t("web.setup.media.folderUnreadable")
        : v2ErrorText(err, t("web.setup.media.addFailed"));
    }
    // Someone who left while the folder was read didn't ask for its library.
    if (!current()) return null;
    const body = libraryRequest({ path, ...draftOf(path), language });
    try {
      await createLibrary(body, profileContext);
    } catch (err) {
      const message = v2ErrorText(err, t("web.setup.media.addFailed"));
      if (!(err instanceof V2ProblemError && err.status === 409)) return message;
      // A library has this folder: ours, when an earlier answer was lost, one
      // another admin set up differently, or one still being deleted.
      const existing = (await fetchAdminLibraries().catch(() => [])).find((library) =>
        library.paths.includes(path),
      );
      const ours =
        existing?.enabled === true &&
        existing.name === body.name &&
        existing.paths.length === 1 &&
        existing.type === body.type &&
        existing.metadata_language === body.metadata_language &&
        existing.realtime_monitoring === body.realtime_monitoring;
      return ours ? null : message;
    }
    return null;
  }

  async function addChosen() {
    const profileContext = captureProfileRequestContext();
    if (adding.current || !canAdd || !profileContext) return;
    const problems: Record<string, ReactNode> = {};
    for (const path of chosen) {
      const problem = problemWith(path);
      if (problem) problems[path] = problem;
    }
    setErrors(problems);
    setPickProblem(null);
    if (Object.keys(problems).length > 0) return;

    adding.current = true;
    setBusy(true);
    const failed: Record<string, ReactNode> = {};
    const done: string[] = [];
    // One at a time: each is its own request, and one that fails leaves the
    // others added. Leaving the screen, or the session, ends the rest.
    const current = () => mounted.current && isCapturedProfileAuthorityActive(profileContext);
    let held = false;
    for (const path of chosen) {
      held = !(await storage.stillReady());
      if (held || !current()) break;
      const problem = await addFolder(path, profileContext, current);
      if (problem) failed[path] = problem;
      else done.push(path);
    }
    await queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    adding.current = false;
    if (!current()) return;
    setCreated((prev) => [...prev, ...done]);
    setBusy(false);
    setErrors(failed);
    // A folder someone else added is in the list above now, not in a row that
    // could say so.
    const listed = queryClient.getQueryData<Library[]>(adminKeys.libraries()) ?? [];
    const elsewhere = Object.keys(failed).find((path) =>
      listed.some((library) => library.enabled && library.paths.includes(path)),
    );
    if (elsewhere) setPickProblem(failed[elsewhere]);
    if (!held && Object.keys(failed).length === 0) onDone();
  }

  const canAdd = storage.state === "ready" && libraries.data !== undefined;

  // Without the list a folder already in a library would be offered again.
  if (libraries.isError && !libraries.data) {
    return (
      <SetupProblem
        step="media"
        title={t("web.setup.media.librariesFailed")}
        onRetry={() => void libraries.refetch()}
      />
    );
  }

  // The logo's bar has room for three lines.
  const names = [
    ...added.map((library) => library.name),
    ...chosen.map((path) => draftOf(path).name.trim()),
  ].filter(Boolean);
  const words =
    names.length > 3 ? [...names.slice(0, 2), `+${numberText(names.length - 2)}`] : names;

  let actions;
  if (chosen.length > 0) {
    actions = (
      <>
        <Button type="submit" size="lg" disabled={busy || !canAdd}>
          {busy ? t("web.setup.media.adding") : t("web.setup.media.add", { count: chosen.length })}
        </Button>
        <Button type="button" size="lg" variant="ghost" onClick={onDone} disabled={busy}>
          {added.length > 0 ? t("web.setup.media.continueWithout") : t("web.setup.media.later")}
        </Button>
      </>
    );
  } else {
    actions = (
      <Button
        type="button"
        size="lg"
        // Going on without media is a way out, not the suggestion.
        variant={added.length > 0 ? "default" : "outline"}
        onClick={onDone}
        disabled={busy}
      >
        {added.length > 0 ? t("web.ui.continue") : t("web.setup.media.later")}
      </Button>
    );
  }

  return (
    <SetupPage step="media" words={words} progress={Math.min(1, names.length / 2)}>
      <SetupHeading title={t("web.setup.media.title")} lede={t("web.setup.media.lede")} />
      <SetupForm busy={busy} onSubmit={() => void addChosen()} actions={actions}>
        {added.length > 0 ? (
          <section aria-labelledby="setup-added">
            <h2 id="setup-added" className="setup-subheading">
              {t("web.setup.ready.librariesTitle")}
            </h2>
            <ul className="setup-list">
              {added.map((library) => {
                const meta = libraryTypeMeta(library.type);
                return (
                  <li key={library.id} className="setup-library">
                    <meta.icon className="text-muted-foreground size-5" aria-hidden="true" />
                    <div className="min-w-0 flex-1">
                      <p dir="auto" className="align-with-page truncate font-medium">
                        {library.name}
                      </p>
                      <p dir="ltr" className="setup-path align-with-page">
                        <PathText path={library.paths[0] ?? ""} />
                      </p>
                    </div>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      aria-label={t("web.setup.library.deleteLabel", { name: library.name })}
                      onClick={() => setRemoving(library)}
                    >
                      <Trash2 />
                    </Button>
                  </li>
                );
              })}
            </ul>
          </section>
        ) : null}

        <FoundFolders
          root={root}
          hasFolders={folders.length > 0}
          onUseRoot={(path) => pick([path])}
        />

        {folders.length > 0 ? (
          <section aria-labelledby="setup-found">
            {root.data?.state === "found" ? (
              <h2 id="setup-found" className="setup-subheading">
                {t("web.setup.media.foundIn", {
                  path: <LtrPath path={root.data.path} />,
                })}
              </h2>
            ) : (
              <h2 id="setup-found" className="sr-only">
                {t("web.setup.media.title")}
              </h2>
            )}
            <ul className="setup-list">
              {folders.map((path) => (
                <FolderRow
                  key={path}
                  path={path}
                  draft={draftOf(path)}
                  error={errors[path]}
                  disabled={busy}
                  onChange={(patch) => change(path, patch)}
                />
              ))}
            </ul>
            {root.data?.state === "found" && root.data.more ? (
              <p className="setup-note">
                {t("web.setup.media.moreFolders", { count: numberText(found.length) })}
              </p>
            ) : null}
          </section>
        ) : null}

        <Button
          type="button"
          variant="outline"
          className="self-start"
          onClick={() => setBrowsing(true)}
        >
          <FolderSearch /> {t("web.setup.media.chooseFolder")}
        </Button>
        {pickProblem ? (
          <p role="alert" className="text-destructive text-sm">
            {pickProblem}
          </p>
        ) : null}

        {chosen.length > 0 ? (
          <div className="setup-language">
            <div>
              <Label htmlFor="setup-language">{t("web.setup.media.language")}</Label>
              <p id="setup-language-hint" className="setup-note">
                {t("web.setup.media.languageHint")}
              </p>
            </div>
            <Select value={language} onValueChange={setChosenLanguage} disabled={busy}>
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

        {noProviders ? (
          <div className="setup-notice" data-tone="warn" role="status">
            <p>{t("web.setup.media.metadataMissing")}</p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className={SETTINGS_BUTTON}
              disabled={providers.some((query) => query.isFetching)}
              onClick={() => providers.forEach((query) => void query.refetch())}
            >
              {t("web.setup.media.checkAgain")}
            </Button>
          </div>
        ) : null}

        <StorageNotice storage={storage} />
      </SetupForm>

      {/* Mounted when opened: it takes its first folder once, and the media
          folder is only known after a moment. */}
      {browsing ? (
        <FolderBrowser
          open
          onOpenChange={setBrowsing}
          initialPath={
            root.data?.state === "found" || root.data?.state === "empty"
              ? root.data.path
              : undefined
          }
          onSelect={(paths) => {
            pick(paths);
            setBrowsing(false);
          }}
          existingPaths={taken}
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
          const { id, paths } = removing;
          deleteLibrary.mutate(id, {
            onSuccess: () => {
              setCreated((prev) => prev.filter((path) => !paths.includes(path)));
              setPickProblem(null);
              setRemoving(null);
            },
          });
        }}
      />
    </SetupPage>
  );
}

function FolderRow({
  path,
  draft,
  error,
  disabled,
  onChange,
}: {
  path: string;
  draft: FolderDraft;
  error?: ReactNode;
  disabled: boolean;
  onChange: (patch: Partial<FolderDraft>) => void;
}) {
  const t = useT();
  const folder = folderName(path);
  const errorId = useId();
  const describedBy = error ? errorId : undefined;
  return (
    <li className="setup-folder" data-checked={draft.checked || undefined}>
      <Checkbox
        checked={draft.checked}
        disabled={disabled}
        aria-label={t("web.setup.media.includeFolder", { folder })}
        aria-describedby={describedBy}
        onCheckedChange={(checked) => onChange({ checked: checked === true })}
      />
      <div className="setup-folder-name">
        {draft.checked ? (
          <Input
            value={draft.name}
            dir="auto"
            aria-label={t("web.setup.media.nameLabel", { folder })}
            aria-describedby={describedBy}
            aria-invalid={error && draft.name.trim() === "" ? true : undefined}
            onChange={(event) => onChange({ name: event.target.value })}
          />
        ) : (
          <p className="flex min-w-0 items-center gap-2">
            <Folder className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
            <bdi className="truncate">{folder}</bdi>
          </p>
        )}
        {draft.checked ? (
          <p dir="ltr" className="setup-path align-with-page">
            <PathText path={path} />
          </p>
        ) : null}
      </div>
      {draft.checked ? (
        <Select value={draft.type} onValueChange={(type) => onChange({ type })} disabled={disabled}>
          <SelectTrigger
            className="setup-folder-type"
            aria-label={t("web.setup.media.typeLabel", { folder })}
            aria-describedby={describedBy}
            aria-invalid={error && draft.type === "" ? true : undefined}
          >
            <SelectValue placeholder={t("web.setup.media.typePlaceholder")} />
          </SelectTrigger>
          <SelectContent>
            {LIBRARY_TYPES.map((type) => (
              <SelectItem key={type.value} value={type.value}>
                {type.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      ) : null}
      {error ? (
        <p id={errorId} role="alert" className="setup-folder-error">
          {error}
        </p>
      ) : null}
    </li>
  );
}

/** What the look for media folders came to, when that isn't a list. */
function FoundFolders({
  root,
  hasFolders,
  onUseRoot,
}: {
  root: ReturnType<typeof useMediaRoot>;
  hasFolders: boolean;
  onUseRoot: (path: string) => void;
}) {
  const t = useT();
  if (root.isPending) {
    return (
      <div role="status" aria-label={t("web.setup.media.looking")} className="space-y-3">
        <Skeleton className="h-14 w-full rounded-xl" />
        <Skeleton className="h-14 w-full rounded-xl" />
      </div>
    );
  }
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
  // A folder picked by hand answers the question; so does any found one.
  if (root.data.state === "found" || hasFolders) return null;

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

function StorageNotice({ storage }: { storage: ReturnType<typeof useStorageReady> }) {
  const t = useT();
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
        <div className="setup-notice" role="status">
          <h2>{t("web.setup.storage.applyingTitle")}</h2>
          <p>{t("web.setup.storage.applyingBody")}</p>
        </div>
      );
    case "slow":
      return (
        <div className="setup-notice" data-tone="warn" role="alert">
          <h2>{t("web.setup.storage.restartSlowTitle")}</h2>
          <p>{t("web.setup.storage.restartSlowBody")}</p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            className={SETTINGS_BUTTON}
            onClick={storage.stopWaiting}
          >
            {t("web.setup.media.checkAgain")}
          </Button>
        </div>
      );
    case "ready":
      // Once files are stored, moving them is the storage page's job.
      if (storage.locked) return null;
      return (
        <p className="setup-note">
          {storage.backend === "s3"
            ? t("web.setup.media.storageS3")
            : t("web.setup.media.storageLocal", {
                link: (chunks) => (
                  <Link
                    to="/admin/settings/storage"
                    className="text-foreground underline underline-offset-2"
                  >
                    {chunks}
                  </Link>
                ),
              })}
        </p>
      );
  }
}
