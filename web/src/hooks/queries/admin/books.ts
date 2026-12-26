import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import type { components } from "@/api/v2/schema";
import { v2, v2ErrorText, V2ProblemError } from "@/api/v2/request";
import { t, type MessageKey } from "@/i18n";

import { adminKeys, catalogKeys } from "../keys";
import { isItemDetailQueryKey } from "../mediaSurfaceRefresh";

type BookEditions = components["schemas"]["AdminBookEditions"];
type UndoableChange = NonNullable<BookEditions["undo"]>;

/** A book's editions as a curator changes them, with the validator that a change has to name. */
interface AdminBook extends BookEditions {
  etag: string;
}

const KEEP_UNDO_MS = 12_000;

/** Adds the validator of an answer to the book in it. */
async function withETag(
  request: (onResponse: (response: Response) => void) => Promise<BookEditions>,
): Promise<AdminBook> {
  let etag = "";
  const book = await request((response) => {
    etag = response.headers.get("ETag") ?? "";
  });
  return { ...book, etag };
}

function readAdminBook(id: string, signal?: AbortSignal): Promise<AdminBook> {
  return withETag((onResponse) =>
    v2("GET /api/v2/admin/books/{id}/editions", { path: { id }, signal, onResponse }),
  );
}

/**
 * Whether the viewer may change the book's editions. The server answers only a curator who may edit
 * every library that holds one of them, and that can end while the page is open.
 */
export function useCanChangeBook(id: string, enabled: boolean): boolean {
  const { data, error } = useQuery({
    queryKey: adminKeys.bookEditions(id),
    queryFn: ({ signal }) => readAdminBook(id, signal),
    enabled,
    retry: false,
    staleTime: 0,
  });
  const refused = error instanceof V2ProblemError && error.status === 403;
  return data !== undefined && !refused;
}

const REFUSALS: Readonly<Record<string, MessageKey>> = {
  separated: "web.detail.books.link.refused.separated",
  not_in_library: "web.detail.books.link.refused.notInLibrary",
  only_edition: "web.detail.books.link.refused.onlyEdition",
  changed_since: "web.detail.books.link.refused.changedSince",
  sqlite_user_store: "web.detail.books.link.refused.sqliteUserStore",
};

const REFUSED_STATUS: Readonly<Record<number, MessageKey>> = {
  403: "web.detail.books.link.refused.libraries",
  404: "web.detail.books.link.refused.gone",
  409: "web.detail.books.link.refused.busy",
  412: "web.detail.books.link.refused.outdated",
  422: "web.detail.books.link.refused.notABook",
};

export function bookChangeRefusal(error: unknown): string | undefined {
  return error instanceof V2ProblemError ? error.problem.errors?.[0]?.code : undefined;
}

/** Why the server refused a change of a book's editions, or that it could not be made. */
export function bookChangeErrorText(error: unknown): string {
  const code = bookChangeRefusal(error);
  const key =
    (code && REFUSALS[code]) ||
    (error instanceof V2ProblemError ? REFUSED_STATUS[error.status] : undefined);
  return key ? t(key) : v2ErrorText(error, t("web.detail.books.link.refused.noAnswer"));
}

function bookChanged(queryClient: QueryClient, book: AdminBook) {
  queryClient.setQueryData(adminKeys.bookEditions(book.book_id), book);
  // Lists gain or lose a book, and the page's rows of other books change with them.
  void queryClient.invalidateQueries({ queryKey: catalogKeys.all });
}

function useUndoBookChange() {
  const queryClient = useQueryClient();
  return useMutation({
    networkMode: "always",
    retry: false,
    mutationFn: async ({ bookId, change }: { bookId: string; change: UndoableChange }) => {
      await v2("POST /api/v2/admin/books/{id}/editions/changes/{change_id}/undo", {
        path: { id: bookId, change_id: change.id },
        retryAuthentication: false,
      });
      return readAdminBook(bookId);
    },
    onSuccess: (book) => {
      toast.success(t("web.detail.books.link.undone"));
      bookChanged(queryClient, book);
    },
    onError: (error) => {
      toast.error(
        // A change is undone once; a second time the server does not find it.
        error instanceof V2ProblemError && error.status === 404
          ? t("web.detail.books.link.refused.undoGone")
          : bookChangeErrorText(error),
      );
      void queryClient.invalidateQueries({ queryKey: catalogKeys.all });
    },
  });
}

export interface BookChange {
  action: "link" | "moveOut" | "choose";
  /** An edition, or for a link the ID of another book, all of whose editions come along. */
  contentId: string;
  /** What happened, in words, for the message with Undo. */
  message: string;
}

/** Changes a book's editions, and offers to undo the change as long as the server does. */
export function useChangeBook(bookId: string) {
  const queryClient = useQueryClient();
  const undo = useUndoBookChange();
  return useMutation({
    // Sent even offline, so it fails at once instead of changing the book later.
    networkMode: "always",
    retry: false,
    mutationFn: async ({ action, contentId }: BookChange) => {
      const known = queryClient.getQueryData<AdminBook>(adminKeys.bookEditions(bookId));
      const { etag } = known ?? (await readAdminBook(bookId));
      const headers = { "If-Match": etag };
      if (action === "moveOut") {
        await v2("DELETE /api/v2/admin/books/{id}/editions/{content_id}", {
          path: { id: bookId, content_id: contentId },
          headers,
          retryAuthentication: false,
        });
        // The answer is empty. An edition leaves a book once, so this names the change.
        const book = await readAdminBook(bookId);
        const { undo } = book;
        const own = undo?.action === "move_out" && undo.content_id === contentId;
        return { book, change: own ? undo : undefined };
      }
      const book = await withETag((onResponse) =>
        action === "link"
          ? v2("PUT /api/v2/admin/books/{id}/editions/{content_id}", {
              path: { id: bookId, content_id: contentId },
              headers,
              retryAuthentication: false,
              onResponse,
            })
          : v2("PUT /api/v2/admin/books/{id}/chosen-edition", {
              path: { id: bookId },
              body: { content_id: contentId },
              headers,
              retryAuthentication: false,
              onResponse,
            }),
      );
      return { book, change: book.change };
    },
    onSuccess: ({ book, change }, { message }) => {
      toast.success(message, {
        duration: KEEP_UNDO_MS,
        // Only this change: undo in the answer can be an earlier one.
        action: change && {
          label: t("web.detail.books.link.undo"),
          onClick: () => undo.mutate({ bookId, change }),
        },
      });
      bookChanged(queryClient, book);
    },
    onError: () => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.bookEditions(bookId) });
      // The page can show the book as one library has it.
      void queryClient.invalidateQueries({
        predicate: (query) => isItemDetailQueryKey(query.queryKey, bookId),
      });
    },
  });
}
