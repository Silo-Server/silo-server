import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Database, FolderOpen, Settings2, SlidersHorizontal } from "lucide-react";

import type { Library } from "@/api/types";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent } from "@/components/ui/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useT, type MessageKey } from "@/i18n";
import { cn } from "@/lib/utils";

import {
  AdvancedFields,
  FolderFields,
  GeneralFields,
  MetadataFields,
  RealtimeMonitoringFields,
} from "./LibraryFormSections";
import {
  LIBRARY_DIALOG_CLASS,
  LibraryDialogFooter,
  LibraryDialogHeader,
} from "./LibraryDialogParts";
import { libraryTypeMeta } from "./libraryTypes";
import { LibraryPosterSection } from "./LibraryPosterSection";
import { useLibraryForm } from "./useLibraryForm";
import type { LibraryFormErrors } from "./useLibraryForm";

export type LibraryEditorSection = "general" | "folders" | "metadata" | "advanced";
type SectionId = LibraryEditorSection;

const SECTIONS: Array<{
  id: SectionId;
  icon: typeof Settings2;
  title: MessageKey;
  description: MessageKey;
}> = [
  {
    id: "general",
    icon: Settings2,
    title: "web.admin.common.libraryEditor.section.general",
    description: "web.admin.common.libraryEditor.section.generalDescription",
  },
  {
    id: "folders",
    icon: FolderOpen,
    title: "web.admin.common.libraryEditor.section.folders",
    description: "web.admin.common.libraryEditor.section.foldersDescription",
  },
  {
    id: "metadata",
    icon: Database,
    title: "web.admin.common.libraryEditor.section.metadata",
    description: "web.admin.common.libraryEditor.section.metadataDescription",
  },
  {
    id: "advanced",
    icon: SlidersHorizontal,
    title: "web.admin.common.libraryEditor.section.advanced",
    description: "web.admin.common.libraryEditor.section.advancedDescription",
  },
];

function sectionForErrors(errors: LibraryFormErrors): SectionId | null {
  if (errors.name) return "general";
  if (errors.paths) return "folders";
  return null;
}

export interface LibraryEditorDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  library: Library | null;
  initialSection?: LibraryEditorSection;
  chapterThumbnailsSupported: boolean;
  /** Undefined when the server does not offer seek previews. */
  trickplaySupported?: boolean;
  /** The server imports sidecar previews and takes trickplay_generate. */
  trickplaySidecarsSupported?: boolean;
}

export function LibraryEditorDialog({
  open,
  onOpenChange,
  library,
  initialSection = "general",
  chapterThumbnailsSupported,
  trickplaySupported,
  trickplaySidecarsSupported,
}: LibraryEditorDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className={cn(LIBRARY_DIALOG_CLASS, "h-[min(40rem,calc(100dvh-4rem))] sm:max-w-3xl")}
      >
        <LibraryEditorBody
          key={`${library?.id ?? "new"}:${initialSection}`}
          library={library}
          initialSection={initialSection}
          chapterThumbnailsSupported={chapterThumbnailsSupported}
          trickplaySupported={trickplaySupported}
          trickplaySidecarsSupported={trickplaySidecarsSupported}
          onClose={() => onOpenChange(false)}
        />
      </DialogContent>
    </Dialog>
  );
}

function LibraryEditorBody({
  library,
  initialSection,
  chapterThumbnailsSupported,
  trickplaySupported,
  trickplaySidecarsSupported,
  onClose,
}: {
  library: Library | null;
  initialSection: LibraryEditorSection;
  chapterThumbnailsSupported: boolean;
  trickplaySupported?: boolean;
  /** The server imports sidecar previews and takes trickplay_generate. */
  trickplaySidecarsSupported?: boolean;
  onClose: () => void;
}) {
  const t = useT();
  const [section, setSection] = useState<SectionId>(initialSection);
  const form = useLibraryForm({ library, onClose });
  // Radix needs the orientation as a prop for arrow-key navigation; the layout
  // itself switches at the same breakpoint (Tailwind's sm) through classes.
  const verticalTabs = useMediaQuery("(min-width: 40rem)", true);
  const triggerRefs = useRef(new Map<SectionId, HTMLButtonElement>());

  const sections = SECTIONS.filter(
    ({ id }) =>
      id !== "advanced" ||
      form.settingSupport.chapterThumbnails ||
      form.settingSupport.introDetection,
  );
  const activeSection = sections.some(({ id }) => id === section) ? section : "general";

  // Keep the active tab visible in the scrolling strip, including when a
  // failed save switches to the section with the error.
  useEffect(() => {
    triggerRefs.current
      .get(activeSection)
      ?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [activeSection]);

  const typeMeta = libraryTypeMeta(form.type);
  const folderCount = form.paths.filter((p) => p.trim()).length;
  const errorSections = new Set<SectionId>();
  if (form.errors.name || form.errors.type) errorSections.add("general");
  if (form.errors.paths) errorSections.add("folders");

  function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const result = form.submit();
    if (!result.ok) {
      const target = sectionForErrors(result.errors);
      if (target) setSection(target);
    }
  }

  return (
    <form onSubmit={handleSubmit} className="flex min-h-0 flex-1 flex-col">
      <LibraryDialogHeader
        icon={typeMeta.icon}
        title={
          library
            ? t("web.admin.common.libraryEditor.dialog.editTitle")
            : t("web.admin.common.libraryEditor.dialog.addTitle")
        }
        description={
          library
            ? t("web.admin.common.libraryEditor.dialog.editDescription", { name: library.name })
            : t("web.admin.common.libraryEditor.dialog.addDescription")
        }
      />

      <Tabs
        value={activeSection}
        onValueChange={(value) => setSection(value as SectionId)}
        orientation={verticalTabs ? "vertical" : "horizontal"}
        className="min-h-0 flex-1 gap-0"
      >
        <div className="border-border shrink-0 overflow-x-auto border-b max-sm:[scrollbar-width:none] sm:overflow-x-visible sm:overflow-y-auto sm:border-e sm:border-b-0 max-sm:[&::-webkit-scrollbar]:hidden">
          <TabsList className="w-max justify-start gap-1 rounded-none bg-transparent px-2 py-1.5 group-data-[orientation=horizontal]/tabs:h-auto sm:w-44 sm:flex-col sm:items-stretch sm:p-3">
            {sections.map(({ id, title, icon: Icon }) => (
              <TabsTrigger
                key={id}
                value={id}
                ref={(el) => {
                  if (el) triggerRefs.current.set(id, el);
                  else triggerRefs.current.delete(id);
                }}
                className="h-11 shrink-0 gap-2 rounded-lg px-3 py-2 sm:h-auto sm:justify-start sm:gap-2.5"
              >
                <Icon className="size-4 shrink-0" />
                <span>{t(title)}</span>
                {errorSections.has(id) ? (
                  <span className="bg-destructive size-1.5 shrink-0 rounded-full sm:ms-auto" />
                ) : id === "folders" && folderCount > 0 ? (
                  <span className="text-muted-foreground font-mono text-[0.625rem] tabular-nums sm:ms-auto">
                    {folderCount}
                  </span>
                ) : null}
              </TabsTrigger>
            ))}
          </TabsList>
        </div>
        <div className="overlay-scroll min-h-0 flex-1 overflow-y-auto">
          {sections.map(({ id, title, description }) => (
            <TabsContent
              key={id}
              value={id}
              className="animate-in fade-in-0 slide-in-from-end-1 px-4 py-5 duration-200 sm:px-6"
            >
              <div className="mb-5 space-y-1">
                <h3 className="text-sm font-semibold">{t(title)}</h3>
                <p className="text-muted-foreground text-xs">{t(description)}</p>
              </div>
              {id === "general" && (
                <GeneralFields
                  form={form}
                  posterSlot={library ? <LibraryPosterSection library={library} /> : null}
                />
              )}
              {id === "folders" && (
                <div className="space-y-5">
                  <FolderFields form={form} />
                  <RealtimeMonitoringFields form={form} />
                </div>
              )}
              {id === "metadata" && <MetadataFields form={form} />}
              {id === "advanced" && (
                <AdvancedFields
                  form={form}
                  chapterThumbnailsSupported={chapterThumbnailsSupported}
                  trickplaySupported={trickplaySupported}
                  trickplaySidecarsSupported={trickplaySidecarsSupported}
                />
              )}
            </TabsContent>
          ))}
        </div>
      </Tabs>

      <LibraryDialogFooter>
        {errorSections.size > 0 ? (
          <p className="text-destructive basis-full text-xs sm:me-auto sm:min-w-0 sm:flex-1 sm:basis-0">
            {[form.errors.name, form.errors.type, form.errors.paths].filter(Boolean).join(" ")}
          </p>
        ) : null}
        <DialogClose asChild>
          <Button type="button" variant="ghost" className="h-11 sm:h-9">
            {t("common.cancel")}
          </Button>
        </DialogClose>
        <Button type="submit" disabled={form.isPending} className="h-11 flex-1 sm:h-9 sm:flex-none">
          {form.isPending
            ? library
              ? t("web.admin.common.libraryEditor.dialog.saving")
              : t("web.admin.common.libraryEditor.dialog.creating")
            : library
              ? t("web.admin.common.libraryEditor.dialog.saveChanges")
              : t("web.admin.common.libraryEditor.dialog.create")}
        </Button>
      </LibraryDialogFooter>
    </form>
  );
}
