import { useMemo, useState } from "react";

import type { CreateLibraryRequest, Library } from "@/api/types";
import {
  useCreateLibrary,
  useSetLibraryProviders,
  useUpdateLibrary,
} from "@/hooks/queries/admin/libraries";
import { useT } from "@/i18n";

import { useLibrarySettings, type LibrarySettingsEdit } from "./useLibrarySettings";

export interface LibraryFormErrors {
  name?: string;
  paths?: string;
}

export interface UseLibraryFormOptions {
  library: Library | null;
  onClose?: () => void;
  onSaved?: (library: Library) => void;
}

export function useLibraryForm({ library, onClose, onSaved }: UseLibraryFormOptions) {
  const t = useT();
  const [name, setName] = useState(library?.name ?? "");
  const [paths, setPaths] = useState<string[]>(library?.paths?.length ? library.paths : [""]);
  const [type, setType] = useState(library?.type ?? "movies");
  const [enabled, setEnabled] = useState(library?.enabled ?? true);
  const [edit, setEdit] = useState<LibrarySettingsEdit>({});
  const settings = useLibrarySettings({ library, type, edit, onEdit: setEdit });
  const [submitAttempted, setSubmitAttempted] = useState(false);

  const createMutation = useCreateLibrary();
  const updateMutation = useUpdateLibrary();
  const setChainMutation = useSetLibraryProviders();

  const isPending =
    createMutation.isPending || updateMutation.isPending || setChainMutation.isPending;

  const allErrors = useMemo<LibraryFormErrors>(() => {
    const next: LibraryFormErrors = {};
    if (!name.trim()) next.name = t("web.admin.common.libraryEditor.errors.nameRequired");
    if (!paths.some((p) => p.trim()))
      next.paths = t("web.admin.common.libraryEditor.errors.pathsRequired");
    // The server keeps accepting a relative folder the library already has.
    else if (
      paths.map((p) => p.trim()).some((p) => p && !p.startsWith("/") && !library?.paths.includes(p))
    )
      next.paths = t("web.admin.common.folderBrowser.absolutePath");
    return next;
  }, [library, name, paths, t]);
  const errors: LibraryFormErrors = submitAttempted ? allErrors : {};

  function updatePath(index: number, value: string) {
    const next = [...paths];
    next[index] = value;
    setPaths(next);
  }

  function addPath() {
    setPaths([...paths, ""]);
  }

  function removePath(index: number) {
    setPaths(paths.filter((_, i) => i !== index));
  }

  function mergeBrowsedPaths(selectedPaths: string[]) {
    const merged = [...paths.filter((path) => path.trim())];
    for (const selectedPath of selectedPaths) {
      if (!merged.includes(selectedPath)) {
        merged.push(selectedPath);
      }
    }
    setPaths(merged.length > 0 ? merged : [""]);
  }

  function handleTypeChange(newType: string) {
    setType(newType);
    if (!library) {
      // Drop any local chain edits: the new type's defaults come from the
      // server, and with a clean chain the create flow lets the server-seeded
      // chain stand instead of writing one back.
      setEdit((current) => ({ ...current, levelChains: undefined, localMetadata: undefined }));
    }
  }

  function finishCreate(created: Library) {
    onSaved?.(created);
    onClose?.();
  }

  function submit(): { ok: boolean; errors: LibraryFormErrors } {
    setSubmitAttempted(true);
    if (allErrors.name || allErrors.paths) {
      return { ok: false, errors: allErrors };
    }

    const body: CreateLibraryRequest = {
      name: name.trim(),
      paths: paths.filter((p) => p.trim()),
      type,
      enabled,
      ...settings.settingsBody(),
    };
    const providers = settings.providersBody;

    if (library) {
      updateMutation.mutate(
        { id: library.id, body },
        {
          onSuccess: () => {
            if (providers) {
              setChainMutation.mutate(
                { id: library.id, body: providers },
                { onSuccess: () => onClose?.() },
              );
            } else {
              onClose?.();
            }
          },
        },
      );
      return { ok: true, errors: {} };
    }

    if (providers) {
      body.providers = providers;
    }
    createMutation.mutate(body, { onSuccess: finishCreate });
    return { ok: true, errors: {} };
  }

  return {
    ...settings,
    name,
    setName,
    paths,
    updatePath,
    addPath,
    removePath,
    mergeBrowsedPaths,
    type,
    handleTypeChange,
    enabled,
    setEnabled,
    errors,
    isPending,
    submit,
  };
}

export type LibraryFormController = ReturnType<typeof useLibraryForm>;
