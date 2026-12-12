import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { waitFor } from "@testing-library/react";
import { expect, it } from "vitest";

import { requestKeys } from "./keys";
import { invalidateRequestSurfaces } from "./useRequests";

it("reads a request list again when a request lands during its first read", async () => {
  // The first read started before the request was saved, so its answer still
  // offers Request; a refetch must not join it and pass that answer off as fresh.
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const list = requestKeys.personMissing("7", "movie");
  let resolveFirst: (value: string) => void = () => undefined;
  let reads = 0;
  const observer = new QueryObserver(client, {
    queryKey: list,
    queryFn: () => {
      reads += 1;
      return reads === 1
        ? new Promise<string>((resolve) => (resolveFirst = resolve))
        : Promise.resolve("after the request");
    },
  });
  const unsubscribe = observer.subscribe(() => undefined);

  invalidateRequestSurfaces(client);
  resolveFirst("before the request");

  await waitFor(() => expect(client.getQueryData(list)).toBe("after the request"));
  expect(reads).toBe(2);
  unsubscribe();
});
