import { ChevronDown } from "lucide-react";
import { useState, type ReactNode } from "react";

import { AdvancedFields, MetadataFields } from "@/components/admin/libraries/LibraryFormSections";
import type { LibrarySettingsController } from "@/components/admin/libraries/useLibrarySettings";
import { useLibraryCapabilities } from "@/hooks/queries/admin/libraries";
import { useT } from "@/i18n";

import { FolderWatch } from "./FolderWatch";

/** Everything else a library can be set to. Each group stays shut until asked for. */
export function LibrarySettings({
  id,
  settings,
  paths,
  /** A new library's language has its own question. */
  isNew,
}: {
  id: string;
  settings: LibrarySettingsController;
  paths: string[];
  isNew: boolean;
}) {
  const t = useT();
  const { data: capabilities } = useLibraryCapabilities();
  const { library, settingSupport } = settings;
  return (
    <ul className="setup-list setup-library-settings">
      <FolderWatch id={id} settings={settings} paths={paths} />
      <Group
        id={`${id}-metadata`}
        title={t("web.setup.library.metadata")}
        hint={t("web.setup.library.metadataHint")}
      >
        <MetadataFields form={settings} withLanguage={!isNew} />
      </Group>
      {settingSupport.chapterThumbnails || settingSupport.introDetection ? (
        <Group
          id={`${id}-previews`}
          title={t("web.setup.library.previews")}
          hint={t("web.setup.library.previewsHint")}
        >
          <AdvancedFields
            form={settings}
            chapterThumbnailsSupported={library?.chapter_thumbnails_supported ?? true}
            trickplaySupported={
              library?.trickplay_supported ??
              (capabilities?.trickplay ? capabilities.trickplay_supported : undefined)
            }
            trickplaySidecarsSupported={capabilities?.trickplay_sidecars === true}
          />
        </Group>
      ) : null}
    </ul>
  );
}

function Group({
  id,
  title,
  hint,
  children,
}: {
  id: string;
  title: string;
  hint: string;
  children: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  return (
    <li>
      <button
        type="button"
        className="setup-group"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen((shown) => !shown)}
      >
        <span className="min-w-0 flex-1">
          <span className="block text-base font-medium">{title}</span>
          <span className="setup-choice-about block">{hint}</span>
        </span>
        <ChevronDown className="size-4 shrink-0" aria-hidden="true" />
      </button>
      <div id={id} hidden={!open} className="setup-group-body">
        {open ? children : null}
      </div>
    </li>
  );
}
