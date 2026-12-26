import { useContext } from "react";
import { EyeOff, Pencil } from "lucide-react";
import { explicitlyHidden, type TVChannel } from "@/api/v2/tv";
import { ActionMenu } from "@/components/calm/ActionMenu";
import { useT } from "@/i18n";
import { channelName } from "./channelName";
import { ChannelActionsContext } from "./useChannelActions";

export function ChannelActionsMenu({
  channel,
  className,
}: {
  channel: TVChannel;
  className?: string;
}) {
  const { visibility, edit } = useContext(ChannelActionsContext);
  const t = useT();
  if (channel.personal ? !edit : !visibility || explicitlyHidden(channel)) return null;
  return (
    <ActionMenu
      label={t("web.collections.admin.moreFor", { name: channelName(channel) })}
      triggerClassName={className}
      items={
        channel.personal
          ? [
              {
                key: "edit",
                icon: Pencil,
                label: t("web.tv.personal.editorTitle"),
                onSelect: () => edit?.(channel.id),
              },
            ]
          : [
              {
                key: "hide",
                icon: EyeOff,
                label: t("web.tv.personal.hide"),
                disabled: visibility?.pending,
                onSelect: () => visibility?.hide(channel),
              },
            ]
      }
    />
  );
}
