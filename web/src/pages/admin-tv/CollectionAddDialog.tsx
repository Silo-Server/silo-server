import { useState } from "react";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { CollectionChannelPicker } from "./CollectionChannelPicker";
import { CollectionGroupPicker } from "./CollectionGroupPicker";
import { withGroups, withOwn, type CollectionContents } from "./collectionContents";

/**
 * Adds to a collection from one place: channels, found and ticked, or whole
 * source groups. It stays open for more, and what it adds is part of the
 * page's unsaved edits.
 */
export function CollectionAddDialog({
  open,
  onOpenChange,
  name,
  contents,
  overflow,
  childProfiles,
  grantsUnread,
  disabled,
  onEdit,
  onClosed,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  name: string;
  contents: CollectionContents;
  overflow: boolean;
  childProfiles: number;
  grantsUnread: boolean;
  disabled: boolean;
  onEdit: (change: (now: CollectionContents) => CollectionContents) => void;
  onClosed: () => void;
}) {
  const t = useT();
  const [added, setAdded] = useState("");
  const say = (key: "addedChannels" | "addedGroups", count: number) =>
    setAdded(
      t(`web.admin.tv.collections.contents.${key}`, { count, count_text: formatCount(count) }),
    );
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setAdded("");
        onOpenChange(next);
      }}
    >
      <DialogContent
        className={cn("flex max-h-[calc(100dvh-2rem)] flex-col gap-4 sm:max-w-2xl", TOUCH_TARGETS)}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          onClosed();
        }}
      >
        <DialogHeader>
          <DialogTitle>{t("web.admin.tv.collections.contents.addTo", { name })}</DialogTitle>
          <DialogDescription>{t("web.admin.tv.collections.contents.addHelp")}</DialogDescription>
        </DialogHeader>
        <Tabs defaultValue="channels" className="min-h-0 flex-1 gap-4 overflow-y-auto p-1">
          <TabsList>
            <TabsTrigger value="channels">
              {t("web.admin.tv.collections.contents.tabChannels")}
            </TabsTrigger>
            <TabsTrigger value="groups">
              {t("web.admin.tv.collections.contents.tabGroups")}
            </TabsTrigger>
          </TabsList>
          <TabsContent value="channels">
            <CollectionChannelPicker
              held={contents.channelIds}
              groups={contents.groups}
              leftOut={contents.leftOut}
              disabled={disabled}
              overflow={overflow}
              // Onto the list as it is now, not as it was when the ids
              // were asked for, and never a channel it holds already.
              onAdd={(ids) => {
                onEdit((now) => withOwn(now, ids));
                const held = new Set(contents.channelIds);
                say("addedChannels", ids.filter((id) => !held.has(id)).length);
              }}
            />
          </TabsContent>
          <TabsContent value="groups">
            <CollectionGroupPicker
              held={contents.groups}
              ownChannels={contents.channelIds}
              childProfiles={childProfiles}
              grantsUnread={grantsUnread}
              disabled={disabled}
              onSync={(groups) => {
                onEdit((now) => withGroups(now, groups));
                say("addedGroups", groups.length);
              }}
              onAddOnce={(ids) => {
                onEdit((now) => withOwn(now, ids));
                const held = new Set(contents.channelIds);
                say("addedChannels", ids.filter((id) => !held.has(id)).length);
              }}
            />
          </TabsContent>
        </Tabs>
        <DialogFooter className="items-center">
          <p role="status" className="text-muted-foreground text-sm sm:me-auto">
            {overflow ? "" : added}
          </p>
          <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
            {t("common.done")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
