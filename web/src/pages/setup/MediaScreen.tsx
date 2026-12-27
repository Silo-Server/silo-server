import { useMemo, useState, type ReactNode } from "react";
import { Folder, FolderSearch, Trash2 } from "lucide-react";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";

import type { Library } from "@/api/types";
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
  fetchFilesystemBrowse,
  useAdminLibraries,
  useDeleteLibrary,
  useLibraryProviderDefaults,
} from "@/hooks/queries/admin/libraries";
import { adminKeys } from "@/hooks/queries/keys";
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
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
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

  const added = libraries.data ?? [];
  const found = root.data?.state === "found" ? root.data.folders : [];
  const folders = withoutAddedFolders([...new Set([...picked, ...sortFolders(found)])], added);
  const draftOf = (path: string) => drafts[path] ?? draftFor(path, typeForFolder(path) !== "");
  const chosen = folders.filter((path) => draftOf(path).checked);

  // Whether an online provider answers for the first type being added. Local
  // metadata files alone give a library no posters or descriptions.
  const providerType = chosen.map((path) => draftOf(path).type).find(Boolean) ?? "movies";
  const providers = useLibraryProviderDefaults(providerType);
  const noProviders =
    providers.data !== undefined &&
    !Object.values(providers.data.levels).some((level) =>
      level.some((entry) => entry.enabled && !entry.local),
    );

  function change(path: string, patch: Partial<FolderDraft>) {
    setDrafts((prev) => ({ ...prev, [path]: { ...draftOf(path), ...patch } }));
    setErrors((prev) => {
      if (!prev[path]) return prev;
      const { [path]: _cleared, ...rest } = prev;
      return rest;
    });
  }

  function pick(paths: string[]) {
    setPicked((prev) => [...new Set([...prev, ...paths])]);
    setDrafts((prev) => ({
      ...prev,
      ...Object.fromEntries(paths.map((path) => [path, { ...draftOf(path), checked: true }])),
    }));
  }

  function problemWith(path: string): string | undefined {
    const draft = draftOf(path);
    if (draft.type === "") return t("web.setup.media.typeMissing");
    if (draft.name.trim() === "") return t("web.setup.media.nameMissing");
    const other = chosen.find((entry) => entry !== path && foldersOverlap(entry, path));
    return other ? t("web.setup.media.overlaps", { path: other }) : undefined;
  }

  async function addChosen() {
    const problems = Object.fromEntries(
      chosen.flatMap((path) => {
        const problem = problemWith(path);
        return problem ? [[path, problem]] : [];
      }),
    );
    setErrors(problems);
    if (Object.keys(problems).length > 0) return;

    setBusy(true);
    const failed: Record<string, string> = {};
    // One at a time: each is its own request, and one that fails leaves the
    // others added.
    for (const path of chosen) {
      try {
        // Creating a library doesn't check its folder, and one Silo can't
        // read would scan as empty.
        await fetchFilesystemBrowse(path);
      } catch {
        failed[path] = t("web.setup.media.folderUnreadable");
        continue;
      }
      try {
        await createLibrary(libraryRequest({ path, ...draftOf(path), language }));
      } catch (err) {
        failed[path] = err instanceof Error ? err.message : t("web.setup.media.addFailed");
      }
    }
    // Before the screen moves on: a request whose answer was lost may have
    // added its library, and then the folder leaves the list here.
    await queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    setBusy(false);
    setErrors(failed);
    if (Object.keys(failed).length === 0) onDone();
  }

  // Without the list a folder already in a library would be offered again.
  if (libraries.isError && !libraries.data) {
    return (
      <SetupProblem
        step="media"
        title={t("web.setup.choices.loadFailed")}
        onRetry={() => void libraries.refetch()}
      />
    );
  }

  const adding = chosen.length > 0;

  let actions;
  if (adding) {
    actions = (
      <>
        <Button
          type="submit"
          size="lg"
          disabled={busy || storage.state !== "ready" || !libraries.data}
        >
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
    <SetupPage step="media">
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
                  path: (
                    <span dir="ltr">
                      <PathText path={root.data.path} />
                    </span>
                  ),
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

        {adding ? (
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

        {adding && noProviders ? (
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

        <StorageNotice storage={storage} />
      </SetupForm>

      <FolderBrowser
        open={browsing}
        onOpenChange={setBrowsing}
        initialPath={root.data && root.data.state !== "missing" ? root.data.path : undefined}
        onSelect={(paths) => {
          pick(paths);
          setBrowsing(false);
        }}
        existingPaths={added.flatMap((library) => library.paths)}
      />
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
          if (removing) deleteLibrary.mutate(removing.id, { onSuccess: () => setRemoving(null) });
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
  error?: string;
  disabled: boolean;
  onChange: (patch: Partial<FolderDraft>) => void;
}) {
  const t = useT();
  const folder = folderName(path);
  const errorId = `setup-error-${path}`;
  return (
    <li className="setup-folder" data-checked={draft.checked || undefined}>
      <Checkbox
        checked={draft.checked}
        disabled={disabled}
        aria-label={t("web.setup.media.includeFolder", { folder })}
        aria-describedby={error ? errorId : undefined}
        onCheckedChange={(checked) => onChange({ checked: checked === true })}
      />
      <div className="setup-folder-name">
        {draft.checked ? (
          <Input
            value={draft.name}
            dir="auto"
            aria-label={t("web.setup.media.nameLabel", { folder })}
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
    const path = (
      <span dir="ltr">
        <PathText path={root.data.path} />
      </span>
    );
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
            {t("web.setup.media.useRoot", { path: emptyRoot })}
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
