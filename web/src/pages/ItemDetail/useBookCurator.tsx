import { useState, type ReactNode } from "react";
import { Link as LinkIcon, MoreHorizontal } from "lucide-react";
import { useLocation, useNavigate } from "react-router";
import { toast } from "sonner";

import type { BookDetail, BookEdition, ItemDetail } from "@/api/types";
import { MetadataActionDialogHost } from "@/components/MediaItemMenu";
import { MediaActionIcon } from "@/components/mediaActionIcons";
import RefreshMetadataDialog from "@/components/RefreshMetadataDialog";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { bookChangeErrorText, useCanChangeBook, useChangeBook } from "@/hooks/queries/admin/books";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { useAuth } from "@/hooks/useAuth";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useT, type Translate } from "@/i18n";
import { buildPlaybackHistoryHref } from "@/lib/mediaNavigation";
import { canCurateMetadata as canCurateMetadataForUser, isActingAdmin } from "@/lib/permissions";

import type { EditionActions } from "./components/BookEditions";
import { editionName, namesOf } from "./components/bookText";
import LinkEditionDialog from "./components/LinkEditionDialog";

function useRights() {
  const { user } = useAuth();
  const { profile, hasSelectedProfile } = useCurrentProfile();
  // Until a stored profile resolves, the null profile would read as "no profile selected" and
  // grant an admin's rights to any profile.
  const resolved = !hasSelectedProfile || Boolean(profile);
  return {
    canCurate: resolved && canCurateMetadataForUser(user, profile),
    seesHistory: resolved && isActingAdmin(user, profile),
  };
}

/** What was moved or chosen, as the message about it names it. */
function changeMessage(t: Translate, item: ItemDetail, edition: BookEdition, moved: boolean) {
  const title = edition.title || item.title;
  const narrators = namesOf(edition.narrators);
  if (!moved) return t("web.detail.books.link.chosen", { edition: editionName(edition) });
  if (narrators) return t("web.detail.books.link.movedNarrated", { title, narrator: narrators });
  return edition.publisher
    ? t("web.detail.books.link.movedPublished", { title, publisher: edition.publisher })
    : t("web.detail.books.link.moved", { title });
}

type CuratorDialog =
  | { kind: "link" | "refresh" }
  | { kind: "edit" | "match"; contentId: string }
  | null;

/** The menus and dialogs of somebody who may edit the book's metadata. */
export function useBookCurator(
  item: ItemDetail,
  book: BookDetail,
  libraryId: number | undefined,
): { menu?: ReactNode; editionActions?: EditionActions; dialogs?: ReactNode } {
  const t = useT();
  const navigate = useNavigate();
  const { search } = useLocation();
  const [dialog, setDialog] = useState<CuratorDialog>(null);
  const { canCurate, seesHistory } = useRights();
  const isBook = item.type === "book";
  const canLink = useCanChangeBook(item.content_id, canCurate && isBook);
  const change = useChangeBook(item.content_id);
  const refresh = useRefreshItemMetadata();
  if (!canCurate) return {};

  const close = () => setDialog(null);
  // A match and a history are an edition's. With only one, this menu is that edition's as well.
  const onlyEdition = book.editions.length === 1 ? book.editions[0] : undefined;
  const changeEdition = (edition: BookEdition, action: "choose" | "moveOut") =>
    change.mutate(
      {
        action,
        contentId: edition.content_id,
        message: changeMessage(t, item, edition, action === "moveOut"),
      },
      { onError: (error) => toast.error(bookChangeErrorText(error)) },
    );

  const editionActions: EditionActions = {
    onEdit: ({ content_id: contentId }) => setDialog({ kind: "edit", contentId }),
    onMatch: ({ content_id: contentId }) => setDialog({ kind: "match", contentId }),
    // The history has plays of an edition, none of a book.
    onHistory: seesHistory
      ? ({ content_id: contentId, format }) =>
          navigate(buildPlaybackHistoryHref({ contentId, type: format }))
      : undefined,
    onDescribeBook: canLink ? (edition) => changeEdition(edition, "choose") : undefined,
    onMoveOut: canLink ? (edition) => changeEdition(edition, "moveOut") : undefined,
  };

  const menu = (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <Button
          variant="secondary"
          size="icon"
          className="shrink-0 rounded-full max-md:size-11"
          title={t("web.detail.actions.more")}
          aria-label={t("web.detail.actions.moreActions")}
        >
          <MoreHorizontal className="h-4 w-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-56 *:max-sm:min-h-11">
        {canLink ? (
          <DropdownMenuItem onSelect={() => setDialog({ kind: "link" })}>
            <LinkIcon aria-hidden="true" />
            {t("web.detail.books.link.title")}
          </DropdownMenuItem>
        ) : null}
        <DropdownMenuItem onSelect={() => setDialog({ kind: "edit", contentId: item.content_id })}>
          <MediaActionIcon action="editMetadata" />
          {t("web.detail.actions.editMetadata")}
        </DropdownMenuItem>
        {onlyEdition ? (
          <DropdownMenuItem onSelect={() => editionActions.onMatch(onlyEdition)}>
            <MediaActionIcon action="matchItem" />
            {t("web.detail.actions.matchItem")}
          </DropdownMenuItem>
        ) : null}
        {onlyEdition && editionActions.onHistory ? (
          <DropdownMenuItem onSelect={() => editionActions.onHistory?.(onlyEdition)}>
            <MediaActionIcon action="viewPlayHistory" />
            {t("web.item.menu.viewPlayHistory")}
          </DropdownMenuItem>
        ) : null}
        <DropdownMenuItem
          disabled={refresh.isPending}
          onSelect={() => setDialog({ kind: "refresh" })}
        >
          <MediaActionIcon action="refreshMetadata" isPending={refresh.isPending} />
          {t("web.detail.actions.refreshMetadata")}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );

  const dialogs = (
    <>
      {dialog?.kind === "edit" || dialog?.kind === "match" ? (
        <MetadataActionDialogHost
          action={dialog.kind}
          contentId={dialog.contentId}
          libraryId={libraryId}
          onClose={close}
        />
      ) : null}
      {canLink ? (
        <LinkEditionDialog
          open={dialog?.kind === "link"}
          onClose={close}
          bookId={item.content_id}
          title={item.title}
        />
      ) : null}
      <RefreshMetadataDialog
        open={dialog?.kind === "refresh"}
        onOpenChange={(open) => !open && close()}
        onConfirm={(mode) => {
          close();
          refresh.mutate({
            item: libraryId === undefined ? item : { ...item, library_id: libraryId },
            mode,
            // Follow a refresh that gives the book another ID, without starting playback again.
            onReplaced: (contentId) => {
              const params = new URLSearchParams(search);
              params.delete("play");
              params.delete("restart");
              navigate(
                { pathname: `/item/${contentId}`, search: params.toString() },
                { replace: true },
              );
            },
          });
        }}
        isPending={refresh.isPending}
      />
    </>
  );
  return { menu, editionActions, dialogs };
}
