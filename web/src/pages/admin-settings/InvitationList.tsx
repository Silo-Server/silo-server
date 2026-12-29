import { Ellipsis, Link2, MailPlus, RotateCw, Trash2, type LucideIcon } from "lucide-react";
import type { ReactNode } from "react";

import type { AdminInvitation as Invitation, InvitationDeliveryChoice } from "@/api/v2/invitations";
import {
  CARD_ACTION_CLASS,
  CardField,
  CardFields,
  DiagnosticsCard,
  DiagnosticsCardList,
} from "@/components/admin/libraries/DiagnosticsListParts";
import { useWideTableLayout } from "@/components/admin/libraries/diagnosticsListState";
import { LineName, MetaLine } from "@/components/MetaLine";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { useAccessGroups } from "@/hooks/queries/admin/accessGroups";
import { useT } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import { emailDir } from "@/lib/direction";
import { cn } from "@/lib/utils";

import { DeliveryLabel } from "./InvitationDisplay";
import { STATUS_BADGES, isLinkInvitation } from "./invitationRules";
import { MENU_ITEM_CLASS } from "./touchClasses";

/** What the invitations list needs from the tab, shared by every row. */
export interface InvitationListProps {
  invitations: Invitation[];
  emailDelivery: boolean;
  viewerIsOwner: boolean;
  /** A resend or revoke is running or failed; row actions wait for it. */
  resending: boolean;
  /** The server would refuse a fresh link, or the settings are loading; revoking still works. */
  resendBlocked: boolean;
  onResend: (invitation: Invitation, delivery: InvitationDeliveryChoice) => void;
  onRevoke: (invitation: Invitation) => void;
}

/** What a row adds to the tab's props: the list's lookup for the group column. */
interface SharedRowProps extends Omit<InvitationListProps, "invitations"> {
  groupName: (invitation: Invitation) => ReactNode;
}

/** Shown when an invitation has no access group, or the groups are loading. */
const NO_GROUP = "—";

/**
 * Names the access group an invitation puts its account in. Only an open
 * invitation without a group reads as the default one: an admin account is never
 * grouped, and a used or revoked invitation loses its group when that is deleted.
 */
function useInvitationGroupName() {
  const t = useT();
  const { data: groups, isLoading } = useAccessGroups();
  return (invitation: Invitation): ReactNode => {
    if (isLoading || invitation.role === "admin") return NO_GROUP;
    if (invitation.access_group_id) {
      const group = groups?.find(({ id }) => String(id) === invitation.access_group_id);
      return group ? <bdi>{group.name}</bdi> : t("web.admin.users.list.unknownGroup");
    }
    const fallback = groups?.find((group) => group.is_default);
    const open = invitation.status === "pending" || invitation.status === "expired";
    if (!fallback || !open) return NO_GROUP;
    return t("web.admin.settings.invitations.create.defaultGroup", {
      name: <bdi>{fallback.name}</bdi>,
    });
  };
}

interface InvitationAction {
  key: string;
  label: string;
  icon: LucideIcon;
  disabled: boolean;
  destructive: boolean;
  run: () => void;
}

/**
 * Everything one invitation row shows, derived once for the table row and the
 * card: the recipient line, its details, the status badge, and the actions the
 * invitation's status allows.
 */
function useInvitationRow(
  invitation: Invitation,
  { emailDelivery, viewerIsOwner, resending, resendBlocked, onResend, onRevoke }: SharedRowProps,
) {
  const t = useT();
  // Resending re-grants the role, so only the Owner resends an admin invitation.
  const resendAllowed = invitation.role !== "admin" || viewerIsOwner;
  const showResend =
    resendAllowed && (invitation.status === "pending" || invitation.status === "expired");
  const showRevoke = invitation.status === "pending";
  const link = isLinkInvitation(invitation);
  // A link invitation's note is how the admin told it apart, so it stays
  // after acceptance fills in the address.
  const shared = invitation.delivery === "link";
  const joinedByLink =
    !link && invitation.status === "accepted" && shared
      ? t("web.admin.settings.invitations.row.joinedByLink")
      : "";
  const note = shared ? invitation.note : undefined;
  const inviter = invitation.invited_by_name;
  // The card and the table row show the same details; `user` wraps the user text.
  const detailParts = (user: (text: string) => ReactNode) => [
    joinedByLink,
    note ? t("web.admin.settings.invitations.row.note", { note: user(note) }) : "",
    inviter ? t("web.admin.settings.invitations.row.invitedBy", { name: user(inviter) }) : "",
  ];

  const actions: InvitationAction[] = [];
  if (showResend) {
    // Replacing the link never emails; an emailed invitation keeps its address.
    actions.push({
      key: "link",
      label: link
        ? t("web.admin.settings.invitations.row.replaceLink")
        : t("web.admin.settings.invitations.row.copyNewLink"),
      icon: link ? RotateCw : Link2,
      disabled: resending || resendBlocked,
      destructive: false,
      run: () => onResend(invitation, "link"),
    });
  }
  if (showResend && !link && emailDelivery) {
    actions.push({
      key: "email",
      label: t("web.admin.settings.invitations.row.emailNewLink"),
      icon: MailPlus,
      disabled: resending || resendBlocked,
      destructive: false,
      run: () => onResend(invitation, "email"),
    });
  }
  if (showRevoke) {
    actions.push({
      key: "revoke",
      label: t("web.admin.settings.invitations.row.revokeLink"),
      icon: Trash2,
      disabled: resending,
      destructive: true,
      run: () => onRevoke(invitation),
    });
  }

  return {
    link,
    recipient: link ? t("web.admin.settings.invitations.row.linkInvitation") : invitation.email,
    // An email reads left to right unless written in a right-to-left script, so on
    // a right-to-left page it keeps its order and a cut one its start. The link
    // invitation's label follows the page.
    recipientDir: link ? undefined : emailDir(invitation.email),
    /** The details as one string, for the card, where they wrap. */
    details: detailParts((text) => text)
      .filter(Boolean)
      .join(" · "),
    /**
     * The details for the table row, cut short on one line. The note and the
     * inviter's name each read in their own direction, so a cut one keeps its
     * start, and each keeps a letter and "…".
     */
    detailsLine: (
      <MetaLine
        className="text-muted-foreground text-xs"
        parts={detailParts((text) => (
          <LineName name={text} />
        ))}
      />
    ),
    badge: STATUS_BADGES[invitation.status],
    expires:
      invitation.status === "pending"
        ? t("web.admin.settings.invitations.row.expires", {
            date: formatDate(invitation.expires_at),
          })
        : "",
    created: formatDate(invitation.created_at),
    actions,
  };
}

/** The invitation history: a table from `xl` up, cards below it. */
export function InvitationList({ invitations, ...props }: InvitationListProps) {
  const t = useT();
  const shared = { ...props, groupName: useInvitationGroupName() };
  const showTable = useWideTableLayout();
  if (!showTable) {
    return (
      <DiagnosticsCardList>
        {invitations.map((inv) => (
          <InvitationCard key={inv.id} invitation={inv} shared={shared} />
        ))}
      </DiagnosticsCardList>
    );
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t("web.admin.settings.invitations.table.recipient")}</TableHead>
          <TableHead>{t("web.admin.settings.invitations.table.role")}</TableHead>
          <TableHead>{t("web.admin.settings.invitations.create.accessGroup")}</TableHead>
          <TableHead>{t("web.admin.settings.invitations.table.status")}</TableHead>
          <TableHead>{t("web.admin.settings.invitations.table.delivery")}</TableHead>
          <TableHead>{t("web.admin.settings.invitations.table.created")}</TableHead>
          <TableHead className="w-32" />
        </TableRow>
      </TableHeader>
      <TableBody>
        {invitations.map((inv) => (
          <InvitationRow key={inv.id} invitation={inv} shared={shared} />
        ))}
      </TableBody>
    </Table>
  );
}

interface RowProps {
  invitation: Invitation;
  shared: SharedRowProps;
}

function InvitationRow({ invitation, shared }: RowProps) {
  const t = useT();
  const row = useInvitationRow(invitation, shared);

  return (
    <TableRow>
      <TableCell className="max-w-60">
        {/* w-fit keeps the recipient on the page's start side. */}
        <div dir={row.recipientDir} className="w-fit max-w-full truncate font-medium">
          {row.recipient}
        </div>
        {row.detailsLine}
      </TableCell>
      <TableCell className="text-muted-foreground capitalize">{invitation.role}</TableCell>
      <TableCell className="text-muted-foreground whitespace-normal">
        <span className="block max-w-48 min-w-28 wrap-anywhere">
          {shared.groupName(invitation)}
        </span>
      </TableCell>
      <TableCell>
        <Badge variant={row.badge.variant}>{t(row.badge.label)}</Badge>
        {/* Below the badge, to leave room for the access group. */}
        {row.expires && <div className="text-muted-foreground mt-1 text-xs">{row.expires}</div>}
      </TableCell>
      <TableCell>
        <DeliveryLabel delivery={invitation.delivery} />
      </TableCell>
      <TableCell className="text-muted-foreground text-sm">{row.created}</TableCell>
      <TableCell>
        <div className="flex justify-end gap-1">
          {row.actions.map((action) => (
            <Button
              key={action.key}
              variant="ghost"
              size="sm"
              onClick={action.run}
              disabled={action.disabled}
              title={action.label}
            >
              <action.icon className="h-4 w-4" />
            </Button>
          ))}
        </div>
      </TableCell>
    </TableRow>
  );
}

/**
 * One invitation as a card. One or two actions show as labeled buttons at the
 * bottom; three move into a menu like the libraries card's.
 */
function InvitationCard({ invitation, shared }: RowProps) {
  const t = useT();
  const row = useInvitationRow(invitation, shared);
  const useMenu = row.actions.length > 2;

  return (
    <DiagnosticsCard>
      <div className="flex items-start gap-3">
        <div className="min-w-0 flex-1 space-y-0.5">
          {/* align-with-page keeps a wrapped email's lines on the page's start side. */}
          <h3
            dir={row.recipientDir}
            className={cn("align-with-page font-medium", row.link ? "break-words" : "break-all")}
          >
            {row.recipient}
          </h3>
          {row.details && (
            <p className="text-muted-foreground text-xs break-words">{row.details}</p>
          )}
        </div>
        {useMenu ? <InvitationCardMenu name={row.recipient} actions={row.actions} /> : null}
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        <Badge variant="secondary" className="capitalize">
          {invitation.role}
        </Badge>
        <Badge variant={row.badge.variant}>{t(row.badge.label)}</Badge>
        {row.expires && <span className="text-muted-foreground text-xs">{row.expires}</span>}
      </div>

      <CardFields>
        <CardField label={t("web.admin.settings.invitations.create.accessGroup")}>
          <span className="wrap-anywhere">{shared.groupName(invitation)}</span>
        </CardField>
        <CardField label={t("web.admin.settings.invitations.table.delivery")}>
          <DeliveryLabel delivery={invitation.delivery} />
        </CardField>
        <CardField label={t("web.admin.settings.invitations.table.created")}>
          {row.created}
        </CardField>
      </CardFields>

      {!useMenu && row.actions.length > 0 ? (
        // The labels are long, so the buttons stack until the card is wide enough.
        <div className="flex flex-col gap-2 sm:flex-row">
          {row.actions.map((action) => (
            <Button
              key={action.key}
              variant="outline"
              className={cn(
                CARD_ACTION_CLASS,
                action.destructive && "text-destructive hover:text-destructive",
              )}
              onClick={action.run}
              disabled={action.disabled}
            >
              <action.icon aria-hidden="true" />
              {action.label}
            </Button>
          ))}
        </div>
      ) : null}
    </DiagnosticsCard>
  );
}

function InvitationCardMenu({ name, actions }: { name: string; actions: InvitationAction[] }) {
  const t = useT();
  const regular = actions.filter((action) => !action.destructive);
  const destructive = actions.filter((action) => action.destructive);
  const item = (action: InvitationAction) => (
    <DropdownMenuItem
      key={action.key}
      className={MENU_ITEM_CLASS}
      variant={action.destructive ? "destructive" : "default"}
      disabled={action.disabled}
      onSelect={action.run}
    >
      <action.icon aria-hidden="true" />
      {action.label}
    </DropdownMenuItem>
  );
  return (
    // Not modal, like the libraries card menu, so an item can open a dialog.
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="icon"
          className="text-muted-foreground data-[state=open]:bg-accent data-[state=open]:text-foreground -me-2 -mt-2 size-11 shrink-0 rounded-[10px]"
          aria-label={t("web.admin.libraries.list.moreActions", { name })}
        >
          <Ellipsis className="size-4" aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-64 max-w-[calc(100vw-2rem)]">
        {regular.map(item)}
        {regular.length > 0 && destructive.length > 0 ? <DropdownMenuSeparator /> : null}
        {destructive.map(item)}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
