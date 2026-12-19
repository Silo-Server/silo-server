import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2, type V2Result } from "@/api/v2/request";
import { adminKeys } from "../keys";
import { serverConnectionKeys } from "../serverConnections";

export type NodePairing = V2Result<"GET /api/v2/admin/node-pairings/{id}">;
export type CreatedNodePairing = V2Result<"POST /api/v2/admin/node-pairings">;
export type NodePairingConnections = V2Result<"GET /api/v2/system/connections">;

export type CreateNodePairingInput = {
  core_url: string;
  spki_sha256?: string;
  pinned_url?: string;
  name: string;
  group?: string;
};

/** States in which the Mac is still being set up, so the dialog keeps polling. */
const OPEN_STATES: ReadonlySet<NodePairing["state"]> = new Set(["pending", "redeemed", "failed"]);

/** The server's addresses and LAN TLS pin, for the address the Mac should use. */
export function useServerConnectionsDocument() {
  return useQuery({
    queryKey: serverConnectionKeys.all(),
    queryFn: () => v2("GET /api/v2/system/connections"),
    retry: false,
    gcTime: 0,
  });
}

/**
 * Creates a pairing. Its command and pairing text, which carry a one-time
 * secret, go to `reveal` and nowhere else: the mutation resolves with nothing,
 * so no query or mutation cache holds them. Never retried.
 */
export function useCreateNodePairing() {
  const queryClient = useQueryClient();
  const renderedAuthority = captureProfileRequestContext();
  const mutation = useMutation({
    retry: false,
    mutationFn: async ({
      input,
      reveal,
    }: {
      input: CreateNodePairingInput;
      reveal: (created: CreatedNodePairing) => void;
    }): Promise<void> => {
      if (!renderedAuthority || !isCapturedProfileAuthorityActive(renderedAuthority)) {
        throw new StaleApiRequestContextError();
      }
      const created = await v2("POST /api/v2/admin/node-pairings", {
        body: input,
        profileContext: renderedAuthority,
        retryAuthentication: false,
      });
      reveal(created);
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.nodes() });
    },
  });
  return {
    isPending: mutation.isPending,
    error: mutation.error,
    reset: mutation.reset,
    create: (input: CreateNodePairingInput, reveal: (created: CreatedNodePairing) => void) =>
      mutation.mutate({ input, reveal }),
  };
}

/** Watches a pairing until the Mac is added or the pairing closes. */
export function useNodePairing(id: string | null) {
  const queryClient = useQueryClient();
  return useQuery({
    queryKey: adminKeys.nodePairing(id ?? ""),
    enabled: id !== null,
    queryFn: async ({ signal }) => {
      const pairing = await v2("GET /api/v2/admin/node-pairings/{id}", {
        path: { id: id ?? "" },
        signal,
      });
      if (pairing.state === "confirmed")
        void queryClient.invalidateQueries({ queryKey: adminKeys.nodes() });
      return pairing;
    },
    refetchInterval: (query) =>
      query.state.data && !OPEN_STATES.has(query.state.data.state) ? false : 2_000,
    retry: false,
    gcTime: 0,
  });
}

/** Cancels an unconfirmed pairing so its command stops working. */
export function useRevokeNodePairing() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => v2("DELETE /api/v2/admin/node-pairings/{id}", { path: { id } }),
    onSettled: (_result, _error, id) => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.nodePairing(id) });
      void queryClient.invalidateQueries({ queryKey: adminKeys.nodes() });
    },
  });
}
