import {
  Antenna,
  ChevronRight,
  LibraryBig,
  ListChecks,
  RadioTower,
  type LucideIcon,
} from "lucide-react";
import { useT } from "@/i18n";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { cn } from "@/lib/utils";

function Choice({
  icon: Icon,
  title,
  help,
  action,
  primary = false,
}: {
  icon: LucideIcon;
  title: string;
  help: string;
  action: () => void;
  primary?: boolean;
}) {
  return (
    <button
      type="button"
      className="border-border hover:bg-surface-hover focus-visible:ring-ring flex w-full items-center gap-3 rounded-2xl border p-4 text-start outline-none focus-visible:ring-2"
      onClick={action}
    >
      <span
        className={cn(
          "grid size-10 shrink-0 place-items-center rounded-xl",
          primary ? "bg-blue-400/15 text-blue-300" : "bg-emerald-400/15 text-emerald-300",
        )}
      >
        <Icon className="size-5" aria-hidden="true" />
      </span>
      <span className="min-w-0 flex-1">
        <span className="block text-sm font-semibold">{title}</span>
        <span className="text-muted-foreground mt-1 block text-xs leading-relaxed">{help}</span>
      </span>
      <ChevronRight
        className="text-muted-foreground size-4 shrink-0 rtl:rotate-180"
        aria-hidden="true"
      />
    </button>
  );
}

export function ChannelChoices({
  onBuild,
  onImport,
}: {
  onBuild: () => void;
  onImport?: () => void;
}) {
  const t = useT();
  return (
    <>
      <Choice
        icon={LibraryBig}
        title={t("web.admin.tv.setup.build")}
        help={t("web.admin.tv.setup.buildHelp")}
        action={onBuild}
        primary
      />
      {onImport && (
        <Choice
          icon={RadioTower}
          title={t("web.admin.tv.setup.import")}
          help={t("web.admin.tv.setup.importHelp")}
          action={onImport}
        />
      )}
    </>
  );
}

export function SetupDialog({
  title,
  onClose,
  children,
}: {
  title: string;
  onClose: () => void;
  children: React.ReactNode;
}) {
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent
        aria-describedby={undefined}
        className="max-h-[90dvh] overflow-y-auto sm:max-w-lg"
      >
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
        </DialogHeader>
        <div className="grid gap-3">{children}</div>
      </DialogContent>
    </Dialog>
  );
}

export function CollectionChoices({
  onManual,
  onGroup,
}: {
  onManual: () => void;
  onGroup: () => void;
}) {
  const t = useT();
  return (
    <>
      <Choice
        icon={ListChecks}
        title={t("web.admin.tv.setup.manual")}
        help={t("web.admin.tv.setup.manualHelp")}
        action={onManual}
        primary
      />
      <Choice
        icon={Antenna}
        title={t("web.admin.tv.setup.fromGroup")}
        help={t("web.admin.tv.setup.groupHelp")}
        action={onGroup}
      />
    </>
  );
}
