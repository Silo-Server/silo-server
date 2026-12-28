import { useRef, useState } from "react";
import { LayoutGrid, Plus } from "lucide-react";
import { useNavigate } from "react-router";

import type { AdminTvWarning } from "@/api/v2/adminTv";
import { Button } from "@/components/ui/button";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";

import { BulkGenreDialog } from "./BulkGenreDialog";
import { NewChannelDialog } from "./NewChannelDialog";
import { ChannelChoices, SetupDialog } from "./SetupChoices";
import { NewSourceDialog } from "./live/NewSourceDialog";
import { JUST_ADDED } from "./live/justAdded";
import { guideSourceHref, sourceHref } from "./live/liveText";

type SetupStep = "choose" | "library" | "import" | "bulk";

/** The empty lineup and the header share the same setup paths and dialogs. */
export function useChannelSetup(canImport: boolean, onWarnings: (found: AdminTvWarning[]) => void) {
  const t = useT();
  const navigate = useNavigate();
  const invalidate = useInvalidateAdminTv();
  const newButton = useRef<HTMLButtonElement>(null);
  const [step, setStep] = useState<SetupStep | null>(null);
  const close = () => {
    setStep(null);
    requestAnimationFrame(() => newButton.current?.focus());
  };
  const openBulk = () => setStep("bulk");
  const trigger = (
    <Button ref={newButton} type="button" onClick={() => setStep("choose")}>
      <Plus className="size-4" aria-hidden="true" />
      {t("web.admin.tv.setup.add")}
    </Button>
  );
  const choices = (
    <ChannelChoices
      onBuild={() => setStep("library")}
      onImport={canImport ? () => setStep("import") : undefined}
    />
  );

  let dialog = null;
  switch (step) {
    case "choose":
      dialog = (
        <SetupDialog title={t("web.admin.tv.setup.choice")} onClose={close}>
          {choices}
          <Button
            variant="ghost"
            className="h-auto justify-start text-start whitespace-normal"
            onClick={openBulk}
          >
            <LayoutGrid aria-hidden="true" />
            {t("web.admin.tv.builder.bulk.title")}
          </Button>
        </SetupDialog>
      );
      break;
    case "import":
      dialog = (
        <NewSourceDialog
          initialKind="tuner"
          onClose={close}
          onCreated={(kind, id) => {
            void invalidate();
            navigate(kind === "guide" ? guideSourceHref(id) : sourceHref(id), {
              state: JUST_ADDED,
            });
          }}
        />
      );
      break;
    case "library":
      dialog = <NewChannelDialog onBulk={openBulk} onClose={close} />;
      break;
    case "bulk":
      dialog = (
        <BulkGenreDialog
          onClose={close}
          onCreated={(found) => {
            close();
            onWarnings(found);
            void invalidate();
          }}
        />
      );
      break;
  }
  return { trigger, choices, dialog };
}
