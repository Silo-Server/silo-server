/**
 * The player module's request boundary for Silo's native `/api/v2` contract.
 *
 * Mirrors `playerFetch` for the v2 surface: the operation is chosen by its
 * `METHOD /path` literal and the path parameters, JSON body and 2xx response
 * are inferred from the generated contract (a type-only import, erased at
 * build time, so the module still ships without app code). The URL, bearer
 * token, profile and device headers all come from PlayerConfig — the host
 * decides where the server is, the player never assumes the app's session.
 *
 * Documented non-2xx responses are RFC 9457 Problem Details; they are thrown
 * as PlayerFetchError with the problem's detail as the message and its type
 * identifier as the code, so callers handle v1 and v2 failures the same way.
 */

import { isProblem, problemDisplayText } from "@/api/v2/request";
import type { paths } from "@/api/v2/schema";
import { t } from "@/i18n";
import type { PlayerConfig } from "./context/PlayerConfigContext";
import { playerFetchResponse, PlayerFetchError } from "./player-fetch";

type SplitKey<K extends string> = K extends `${infer M} ${infer P}` ? [Lowercase<M>, P] : never;

type OperationOf<K extends string> =
  SplitKey<K> extends [infer M extends string, infer P extends keyof paths]
    ? M extends keyof paths[P]
      ? NonNullable<paths[P][M]>
      : never
    : never;

type PathParamsOf<Op> = Op extends { parameters: { path: infer P extends object } } ? P : never;

type QueryOf<Op> = Op extends { parameters: { query?: infer Q extends object } } ? Q : never;

type BodyOf<Op> = Op extends { requestBody: { content: { "application/json": infer B } } }
  ? B
  : never;

type FormOf<Op> = Op extends { requestBody: { content: { "multipart/form-data": infer F } } }
  ? F
  : never;
type FormFields<Op> = [FormOf<Op>] extends [never]
  ? never
  : { [P in keyof FormOf<Op>]: Blob | string };

// Session headers come from PlayerConfig; a caller supplies only the
// operation's own headers, such as an If-Match validator.
type SessionHeader = "authorization" | "x-profile-id" | "x-profile-token" | "x-device-id";
type HeadersOf<Op> = Op extends { parameters: { header?: infer H extends object } }
  ? [H] extends [never]
    ? never
    : {
        [Key in keyof H as Key extends string
          ? Lowercase<Key> extends SessionHeader
            ? never
            : Key
          : Key]: H[Key];
      }
  : never;
type HeaderOptions<Op> = [HeadersOf<Op>] extends [never]
  ? unknown
  : keyof HeadersOf<Op> extends never
    ? unknown
    : Record<never, never> extends HeadersOf<Op>
      ? { headers?: HeadersOf<Op> }
      : { headers: HeadersOf<Op> };

type SuccessStatus = 200 | 201 | 202 | 203 | 204;

type SuccessOf<Op> = Op extends { responses: infer R }
  ? {
      [S in keyof R & SuccessStatus]: R[S] extends { content: { "application/json": infer T } }
        ? T
        : undefined;
    }[keyof R & SuccessStatus]
  : never;

/** Every `METHOD /api/v2/...` literal the generated contract can type. */
export type PlayerV2Key = `${string} ${keyof paths & string}`;

/** The JSON request body of a v2 operation (`never` when it has none). */
export type PlayerV2Body<K extends PlayerV2Key> = BodyOf<OperationOf<K>>;

export type PlayerV2Options<K extends PlayerV2Key> = {
  signal?: AbortSignal;
  query?: QueryOf<OperationOf<K>>;
  /** Inspect a successful response's metadata, such as its ETag. */
  onResponse?: (response: Response) => void;
} & HeaderOptions<OperationOf<K>> &
  ([PathParamsOf<OperationOf<K>>] extends [never]
    ? unknown
    : { path: PathParamsOf<OperationOf<K>> }) &
  ([PlayerV2Body<K>] extends [never] ? unknown : { body: PlayerV2Body<K> }) &
  ([FormFields<OperationOf<K>>] extends [never] ? unknown : { form: FormFields<OperationOf<K>> });

/**
 * The origin the v2 routes hang off. Strip the configured API version because
 * route literals already carry their "/api/v2/..." prefix. Older embedding
 * hosts may still provide the bridge base URL.
 */
export function playerV2Origin(config: Pick<PlayerConfig, "apiBaseUrl">): string {
  return config.apiBaseUrl.replace(/\/api\/v[12]\/?$/, "");
}

/** Where the playback operations live: the account's by default, or the host's own path. */
export function playbackBaseUrl(
  config: Pick<PlayerConfig, "apiBaseUrl" | "playbackBasePath">,
): string {
  return `${playerV2Origin(config)}${config.playbackBasePath ?? "/api/v2/playback"}`;
}

function buildV2Url(route: string, pathParams: Record<string, string | number> | undefined) {
  return route.replace(/\{([^}]+)\}/g, (_match, name: string) => {
    const value = pathParams?.[name];
    if (value === undefined) {
      throw new Error(`playerV2: missing path parameter "${name}" for ${route}`);
    }
    return encodeURIComponent(String(value));
  });
}

function definedHeaders(headers: Record<string, string | undefined> | undefined) {
  const out: Record<string, string> = {};
  for (const [name, value] of Object.entries(headers ?? {})) {
    if (value !== undefined) out[name] = value;
  }
  return out;
}

/**
 * Performs one v2 request with the player's own credentials. Resolves to the
 * decoded 2xx body (undefined for an empty response) and throws
 * PlayerFetchError for anything else.
 */
export async function playerV2<K extends PlayerV2Key>(
  config: PlayerConfig,
  key: K,
  options: PlayerV2Options<K>,
): Promise<SuccessOf<OperationOf<K>>> {
  const [method, route] = key.split(" ", 2) as [string, string];
  const { signal, path, query, body, form, headers, onResponse } = options as {
    signal?: AbortSignal;
    headers?: Record<string, string | undefined>;
    onResponse?: (response: Response) => void;
    path?: Record<string, string | number>;
    query?: Record<string, unknown>;
    body?: unknown;
    form?: Record<string, Blob | string | undefined>;
  };

  const params = new URLSearchParams();
  for (const [name, value] of Object.entries(query ?? {})) {
    for (const entry of Array.isArray(value) ? value : [value]) {
      if (entry !== undefined && entry !== null) params.append(name, String(entry));
    }
  }
  const search = params.size > 0 ? `?${params}` : "";
  let requestBody: BodyInit | undefined = body === undefined ? undefined : JSON.stringify(body);
  if (form) {
    const multipart = new FormData();
    for (const [name, value] of Object.entries(form)) {
      if (value !== undefined) multipart.set(name, value);
    }
    requestBody = multipart;
  }
  const res = await playerFetchResponse(
    config,
    `${playerV2Origin(config)}${buildV2Url(route, path)}${search}`,
    {
      method,
      headers: { ...definedHeaders(headers), Accept: "application/json" },
      signal,
      body: requestBody,
    },
  );

  const text = await res.text().catch(() => "");
  // Without a problem document (a proxy's HTML page, an empty body) the player
  // has nothing readable to show beyond its own message: the body is markup
  // and the status text is untranslated.
  const requestFailed = t("web.player.error.requestFailed");
  if (!res.ok) {
    let message = requestFailed;
    let code: string | undefined;
    try {
      const parsed: unknown = JSON.parse(text);
      // Only a problem document's text is shown. Other JSON (a gateway's own
      // error object) is not the server's answer.
      if (isProblem(parsed)) {
        // A validation problem's own detail only points at its field errors,
        // which say what to fix.
        const fieldDetails = (parsed.errors ?? [])
          .map((error) => error.detail?.trim())
          .filter(Boolean)
          .join(" ");
        const detail = fieldDetails || parsed.detail?.trim() || parsed.title.trim();
        message = problemDisplayText(parsed, detail || message);
        const segment = parsed.type.split("?")[0]?.split("/").pop() ?? "";
        code = segment.replace(/#.*$/, "") || undefined;
      }
    } catch {
      // Not JSON, or a problem with malformed fields: keep the player's own
      // message so the caller still gets a PlayerFetchError.
    }
    throw new PlayerFetchError(res.status, message, code, text);
  }

  onResponse?.(res);
  if (text.trim() === "") return undefined as SuccessOf<OperationOf<K>>;
  try {
    return JSON.parse(text) as SuccessOf<OperationOf<K>>;
  } catch {
    throw new PlayerFetchError(res.status, requestFailed, undefined, text);
  }
}
