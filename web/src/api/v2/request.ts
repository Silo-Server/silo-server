/**
 * The typed request boundary for Silo's native `/api/v2` contract.
 *
 * `v2("GET /api/v2/progress", { query: { limit: 20 } })` selects an operation
 * by its `METHOD /path` literal and infers the path parameters, query, JSON
 * body, and 2xx response type from the generated `paths` type in ./schema.ts.
 * Documented non-2xx responses are RFC 9457 Problem Details and are thrown as
 * `V2ProblemError`; anything the contract does not describe (an HTML error
 * page, an unparseable body) is a `V2TransportError`; a failed fetch rejects
 * with the network error itself. A read the server does not finish answering
 * within its deadline is a `V2TimeoutError`.
 *
 * Session handling (bearer token, refresh-then-retry on 401, profile and
 * device headers) is the same machinery the v1 client uses, shared through
 * `fetchWithSession`. This module never touches `/api/v1`.
 */
import {
  captureSessionIdentity,
  fetchWithSession,
  getAccessToken,
  isProfileRequestContextCurrent,
  isSessionIdentityCurrent,
  reportProfileUnverified,
  SessionRefreshUnavailableError,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "../client";
import { API_READ_TIMEOUT_MS, startRequestDeadline } from "../requestDeadline";
import { serverText, t } from "@/i18n";
import { askForFreshSecondFactor } from "@/lib/freshSecondFactor";
import type { v2Operations } from "./operations";
import { problemId } from "./problemId";
import type { components, paths } from "./schema";

// ---------------------------------------------------------------------------
// Operation selection: `METHOD /path` literal -> generated operation type.
// The generated `operations` interface carries no method or path, so the
// path-keyed `paths` type is the only one that lets a single string literal
// pin down every part of the request. Errors carry that key as their
// `operationId`, so the generated ./operations.ts map is used only for types
// and stays out of the bundle.
// ---------------------------------------------------------------------------

/** Every `METHOD /path` the committed v2 OpenAPI document declares. */
export type V2OperationKey = keyof typeof v2Operations;

// These operations exchange their own credentials or create a login flow.
// A refusal cannot be repaired by refreshing a previously stored session.
const authExchangeOperations = new Set<V2OperationKey>([
  "POST /api/v2/auth/app-sign-in/{flow}/password",
  "POST /api/v2/auth/app-sign-in/{flow}/second-factor",
  "POST /api/v2/auth/login",
  "POST /api/v2/auth/login/second-factor",
  "POST /api/v2/auth/oauth/complete",
  "POST /api/v2/auth/refresh",
  "POST /api/v2/auth/setup",
  "POST /api/v2/auth/signup",
  "POST /api/v2/auth/device/start",
  "POST /api/v2/auth/device/poll",
]);

// Read operations sent as POST use the same deadline as GET.
const readOnlyPostOperations = new Set<V2OperationKey>([
  "POST /api/v2/catalog/items/batch",
  "POST /api/v2/catalog/query",
  "POST /api/v2/tv/channels/{channel_id}/tune",
  "POST /api/v2/admin/sections/preview",
  "POST /api/v2/admin/tv/sources/{source_id}/groups/lookup",
  "POST /api/v2/direct-download/links",
  // The link's token goes in the body to stay out of the URL.
  "POST /api/v2/password-resets/lookup",
  "POST /api/v2/invitations/lookup",
]);

/**
 * The deadline a request gets when its caller sets none: reads fail with
 * `V2TimeoutError` after `API_READ_TIMEOUT_MS`. Writes have no deadline, since
 * abandoning one leaves its outcome unknown, and uploads may legitimately run
 * for minutes.
 */
function defaultTimeoutMs(method: string, key: V2OperationKey): number | false {
  if (method === "GET" || method === "HEAD" || readOnlyPostOperations.has(key)) {
    return API_READ_TIMEOUT_MS;
  }
  return false;
}

type SplitKey<K extends string> = K extends `${infer M} ${infer P}` ? [Lowercase<M>, P] : never;

type OperationOf<K extends V2OperationKey> =
  SplitKey<K> extends [infer M extends string, infer P extends keyof paths]
    ? M extends keyof paths[P]
      ? NonNullable<paths[P][M]>
      : never
    : never;

type ParamsOf<Op> = Op extends { parameters: infer P } ? P : never;

type PathParamsOf<Op> = ParamsOf<Op> extends { path: infer P extends object } ? P : never;

type QueryOf<Op> =
  ParamsOf<Op> extends { query?: infer Q extends object }
    ? [Q] extends [never]
      ? never
      : Q
    : never;

type SessionHeader =
  | "authorization"
  | "x-profile-id"
  | "x-profile-token"
  | "x-device-id"
  | "x-silo-device-id";
type CallerHeaders<H extends object> = {
  [Key in keyof H as Key extends string
    ? Lowercase<Key> extends SessionHeader
      ? never
      : Key
    : Key]: H[Key];
};
type HeadersOf<Op> =
  ParamsOf<Op> extends { header?: infer H extends object }
    ? [H] extends [never]
      ? never
      : keyof CallerHeaders<H> extends never
        ? never
        : CallerHeaders<H>
    : never;

type BodyOf<Op> = Op extends { requestBody: { content: { "application/json": infer B } } }
  ? B
  : never;

// An operation whose JSON body the server marks optional (`requestBody?`).
// `requestBody?: never` (no body at all) must not match, and `[never]` is
// assignable to any tuple, so it is excluded first.
type OptionalBodyOf<Op> = Op extends { requestBody?: infer R }
  ? [NonNullable<R>] extends [never]
    ? never
    : [NonNullable<R>] extends [{ content: { "application/json": infer B } }]
      ? B
      : never
  : never;

type FormBodyOf<Op> = Op extends { requestBody: { content: { "multipart/form-data": infer F } } }
  ? F
  : never;

type SuccessStatus = 200 | 201 | 202 | 203 | 204;

type SuccessOf<Op> = Op extends { responses: infer R }
  ? {
      [S in keyof R & SuccessStatus]: R[S] extends { content: { "application/json": infer T } }
        ? T
        : undefined;
    }[keyof R & SuccessStatus]
  : never;

// ---------------------------------------------------------------------------
// Nominal separation from the handwritten v1 mirror (src/api/types.ts).
// A v2 success value carries a compile-time-only brand, so a v1 type that
// happens to share a shape cannot satisfy a parameter typed against the v2
// contract. The brand is applied once, here, after the body is decoded.
// ---------------------------------------------------------------------------

declare const v2Contract: unique symbol;

/** A value decoded from a v2 response. Structural look-alikes from v1 do not carry the brand. */
export type V2<T> = T extends object ? T & { readonly [v2Contract]: "api/v2" } : T;

function brand<T>(value: T): V2<T> {
  // The brand is a phantom type; the decoded object is returned as is.
  return value as V2<T>;
}

/** The 2xx response type of a v2 operation. */
export type V2Result<K extends V2OperationKey> = V2<SuccessOf<OperationOf<K>>>;

/** The JSON request body type of a v2 operation (`never` when it has none). */
export type V2Body<K extends V2OperationKey> = BodyOf<OperationOf<K>>;

/** The JSON body of a v2 operation that may be sent without one (`never` otherwise). */
export type V2OptionalBody<K extends V2OperationKey> = [V2Body<K>] extends [never]
  ? OptionalBodyOf<OperationOf<K>>
  : never;

/**
 * The multipart form of a v2 operation (`never` when it has none): each
 * declared part is sent as a file or a text field.
 */
export type V2Form<K extends V2OperationKey> = [FormBodyOf<OperationOf<K>>] extends [never]
  ? never
  : { [P in keyof FormBodyOf<OperationOf<K>>]: Blob | string };

/** The query parameter type of a v2 operation (`never` when it has none). */
export type V2Query<K extends V2OperationKey> = QueryOf<OperationOf<K>>;

/** The path parameter type of a v2 operation (`never` when it has none). */
export type V2PathParams<K extends V2OperationKey> = PathParamsOf<OperationOf<K>>;

/** Only headers declared by the operation; required validators remain required. */
export type V2Headers<K extends V2OperationKey> = HeadersOf<OperationOf<K>>;

// ---------------------------------------------------------------------------
// Request options: only the parts the operation declares are accepted, and
// the whole options object is optional when nothing is required.
// ---------------------------------------------------------------------------

type QueryScalar = string | number | boolean | null | undefined;
type QueryValue = QueryScalar | readonly QueryScalar[];

interface CommonOptions {
  signal?: AbortSignal;
  /**
   * Account, profile, and PIN authority captured when a queued intent was
   * created. The request is sent with exactly those headers rather than the
   * current session's, and is refused (`StaleApiRequestContextError`) once
   * the account or server has changed underneath it.
   */
  profileContext?: ProfileRequestContextSnapshot;
  /** For a captured profile, defer deselection until its inline PIN prompt closes. */
  pinPrompt?: AbortSignal;
  /** Let the browser finish the request after navigation or tab close. */
  keepalive?: boolean;
  /** Disable refresh-and-replay for a mutation that must be sent only once. */
  retryAuthentication?: boolean;
  /** Inspect metadata from a successfully decoded response, such as its ETag. */
  onResponse?: (response: Response) => void;
  /**
   * How long to wait for the complete response before failing with
   * `V2TimeoutError`; `false` waits indefinitely. Reads default to
   * `API_READ_TIMEOUT_MS`, other requests to no limit.
   */
  timeoutMs?: number | false;
}

export type V2RequestOptions<K extends V2OperationKey> = CommonOptions &
  ([V2PathParams<K>] extends [never] ? unknown : { path: V2PathParams<K> }) &
  ([V2Query<K>] extends [never] ? unknown : { query?: V2Query<K> }) &
  ([V2Body<K>] extends [never] ? unknown : { body: V2Body<K> }) &
  ([V2OptionalBody<K>] extends [never] ? unknown : { body?: V2OptionalBody<K> }) &
  ([V2Form<K>] extends [never] ? unknown : { form: V2Form<K> }) &
  ([V2Headers<K>] extends [never]
    ? unknown
    : Record<never, never> extends V2Headers<K>
      ? { headers?: V2Headers<K> }
      : { headers: V2Headers<K> });

/** The arguments after the operation key: options, optional when nothing is required. */
export type V2RequestArgs<K extends V2OperationKey> =
  Record<never, never> extends V2RequestOptions<K>
    ? [options?: V2RequestOptions<K>]
    : [options: V2RequestOptions<K>];

// ---------------------------------------------------------------------------
// Problem Details.
// ---------------------------------------------------------------------------

/** An RFC 9457 problem as the v2 contract emits it (application/problem+json). */
export type Problem = components["schemas"]["Problem"];

/** One field-level validation detail inside a `validation_failed` problem. */
export type ProblemError = components["schemas"]["ProblemError"];

export { problemId };

/**
 * A field error's text for display: `error.field.<code>` in a translated
 * interface, else the server's `detail` exactly as sent.
 */
export function problemFieldDetail(error: ProblemError): string {
  return serverText(`error.field.${error.code}`, undefined, error.detail);
}

/**
 * A documented v2 error: the server answered with a Problem Details body.
 * `message` is its text for display. In English it is the server's `detail`
 * (or `title`). In a translated interface it is the catalog's text for the
 * first field error's code (`error.field.<code>`), else for the problem type
 * (`error.<type>`), else that same `detail`. It is fixed in the language of the
 * moment the error arrived, and stays a plain data property so the error
 * clones and logs like any other.
 */
export class V2ProblemError extends Error {
  /** The request's `METHOD /path` key, e.g. `GET /api/v2/users/me`; a name for errors built by hand. */
  readonly operationId: string;
  readonly problem: Problem;
  readonly status: number;
  /** The problem identifier, e.g. `authentication_required` or `validation_failed`. */
  readonly problemType: string;
  /** The `Retry-After` delay in seconds when the server sent one (rate limits, busy backends). */
  readonly retryAfterSeconds: number | null;
  /** Current validator supplied with a precondition failure; never applied automatically. */
  readonly currentETag: string | null;
  /** The response headers, for the few problems that carry an operation-specific one. */
  readonly headers: Headers;

  constructor(
    operationId: string,
    problem: Problem,
    retryAfterSeconds: number | null = null,
    currentETag: string | null = null,
    headers: Headers = new Headers(),
  ) {
    super(problemText(problem));
    this.name = "V2ProblemError";
    this.operationId = operationId;
    this.problem = problem;
    this.status = problem.status;
    this.problemType = problemId(problem);
    this.retryAfterSeconds = retryAfterSeconds;
    this.currentETag = currentETag;
    this.headers = headers;
  }
}

/** The problem identifier of a failed request; empty when no server answered with one. */
export function problemTypeOf(error: unknown): string {
  return error instanceof V2ProblemError ? error.problemType : "";
}

/** A problem's display text in the current language; see `V2ProblemError`. */
function problemText(problem: Problem): string {
  return problemDisplayText(problem, problem.detail || problem.title);
}

/**
 * The display text for a problem body parsed outside `v2()` (the player's own
 * fetches). `english` is what the caller shows today, always kept in English;
 * a translated interface shows `error.field.<code>` of the first field error,
 * then `error.<type>`, then `english`.
 */
export function problemDisplayText(
  problem: { type?: unknown; errors?: { code?: unknown }[] },
  english: string,
): string {
  const type = typeof problem.type === "string" ? problemId({ type: problem.type }) : "";
  const text = type ? serverText(`error.${type}`, undefined, english) : english;
  const code = problem.errors?.[0]?.code;
  return typeof code === "string" ? serverText(`error.field.${code}`, undefined, text) : text;
}

/**
 * Whether the server answered that there is nothing to show. A proxy's 404 page
 * is a `V2TransportError`, not this: only the contract can say a resource is
 * missing, and it says so the same way for hidden resources.
 */
export function isNotFoundProblem(error: unknown): boolean {
  return error instanceof V2ProblemError && error.status === 404;
}

/**
 * The text to show for a failed v2 request: the server's answer (a
 * `V2ProblemError`) or the session layer's translated notice that a refresh
 * got no verdict, else `fallback`. A failed fetch (`TypeError`), a
 * `V2TimeoutError`, or a `V2TransportError` (a proxy's error page) carries
 * developer English, not text written for the reader.
 */
export function v2ErrorText(error: unknown, fallback: string): string {
  return error instanceof V2ProblemError || error instanceof SessionRefreshUnavailableError
    ? error.message
    : fallback;
}

/**
 * Like `v2ErrorText`, for actions whose own code also throws translated
 * `Error`s (a value that doesn't parse, a batch that stopped part-way): any
 * `Error`'s message, except the ones written in developer English: a failed
 * fetch (`TypeError`), an unparseable body (`SyntaxError`), a browser API's
 * refusal (`DOMException`), a `V2TimeoutError`, a `V2TransportError`, or a
 * `StaleApiRequestContextError`. Those, and anything that isn't an `Error`,
 * get `fallback`.
 */
export function readableErrorText(error: unknown, fallback: string): string {
  const developerText =
    error instanceof TypeError ||
    error instanceof SyntaxError ||
    error instanceof DOMException ||
    error instanceof V2TimeoutError ||
    error instanceof V2TransportError ||
    error instanceof StaleApiRequestContextError;
  return error instanceof Error && !developerText ? error.message : fallback;
}

/**
 * Whether a failed v2 request may succeed if sent again later: the server was
 * busy (429, 5xx), never answered (a network error, the deadline), or a
 * session refresh got no verdict. Any other 4xx is the server's answer.
 */
export function isTransientV2Error(error: unknown): boolean {
  if (error instanceof V2ProblemError) return error.status === 429 || error.status >= 500;
  if (error instanceof V2TransportError)
    return error.status === 0 || error.status === 429 || error.status >= 500;
  return (
    error instanceof TypeError ||
    error instanceof V2TimeoutError ||
    error instanceof SessionRefreshUnavailableError
  );
}

/** How long to wait before retrying `error`: `fallbackMs`, or longer when the server sent `Retry-After`. */
export function v2RetryDelayMs(error: unknown, fallbackMs: number): number {
  const retryAfter =
    error instanceof V2ProblemError || error instanceof V2TransportError
      ? error.retryAfterSeconds
      : null;
  return retryAfter === null ? fallbackMs : Math.max(fallbackMs, retryAfter * 1000);
}

/** Parses a delta-seconds `Retry-After` header; an HTTP-date form is not a contract shape. */
function retryAfterSecondsOf(res: Response): number | null {
  const raw = res.headers.get("Retry-After");
  if (!raw) return null;
  const seconds = Number(raw.trim());
  return Number.isFinite(seconds) && seconds > 0 ? seconds : null;
}

/**
 * A response the contract does not describe: a non-JSON body (an HTML error
 * page from a proxy, a truncated stream) or a status without a problem
 * document. Distinct from `V2ProblemError` so callers never treat a gateway
 * page as a contract answer.
 */
export class V2TransportError extends Error {
  /** The request's `METHOD /path` key, e.g. `GET /api/v2/users/me`; a name for errors built by hand. */
  readonly operationId: string;
  readonly status: number;
  /** The `Retry-After` delay in seconds when the response carried one (a proxy's 429 or 503). */
  readonly retryAfterSeconds: number | null;

  constructor(
    operationId: string,
    status: number,
    reason: string,
    retryAfterSeconds: number | null = null,
  ) {
    super(`${operationId}: ${reason} (HTTP ${status})`);
    this.name = "V2TransportError";
    this.operationId = operationId;
    this.retryAfterSeconds = retryAfterSeconds;
    this.status = status;
  }
}

/**
 * The server did not answer within the request's deadline: it accepted the
 * connection and then went quiet (a frozen process, a black-holed network, a
 * stuck reverse proxy). A caller's own abort is not this; it rejects with the
 * caller's reason.
 */
export class V2TimeoutError extends Error {
  /** The request's `METHOD /path` key, e.g. `GET /api/v2/users/me`; a name for errors built by hand. */
  readonly operationId: string;
  readonly timeoutMs: number;

  constructor(operationId: string, timeoutMs: number) {
    super(`${operationId}: the server did not respond within ${Math.round(timeoutMs / 1000)} s`);
    this.name = "V2TimeoutError";
    this.operationId = operationId;
    this.timeoutMs = timeoutMs;
  }
}

// ---------------------------------------------------------------------------
// The request.
// ---------------------------------------------------------------------------

/** Identifies this client to the server; the same header pair the contract fixtures send. */
export const V2_CLIENT_HEADERS: Readonly<Record<string, string>> = {
  "X-Silo-Client": "Silo Web",
  "X-Silo-Client-Version": typeof __SILO_WEB_VERSION__ === "string" ? __SILO_WEB_VERSION__ : "dev",
};

export function isProblem(value: unknown): value is Problem {
  if (typeof value !== "object" || value === null) return false;
  const candidate = value as Record<string, unknown>;
  return (
    typeof candidate.type === "string" &&
    typeof candidate.title === "string" &&
    typeof candidate.status === "number"
  );
}

function isJsonMediaType(contentType: string | null): boolean {
  if (!contentType) return false;
  const mediaType = contentType.split(";")[0]?.trim().toLowerCase() ?? "";
  return mediaType === "application/json" || mediaType.endsWith("+json");
}

function buildUrl(
  route: string,
  pathParams: Record<string, string | number> | undefined,
  query: Record<string, QueryValue> | undefined,
): string {
  const url = route.replace(/\{([^}]+)\}/g, (_match, name: string) => {
    const value = pathParams?.[name];
    if (value === undefined) {
      throw new Error(`v2: missing path parameter "${name}" for ${route}`);
    }
    return encodeURIComponent(String(value));
  });
  if (!query) return url;
  const search = new URLSearchParams();
  for (const [name, value] of Object.entries(query)) {
    if (value === undefined || value === null) continue;
    // Array parameters are declared `explode` in the contract: one repeated
    // parameter per member, never a comma-joined list.
    if (Array.isArray(value)) {
      for (const member of value as readonly QueryScalar[]) {
        if (member === undefined || member === null) continue;
        search.append(name, String(member));
      }
      continue;
    }
    search.set(name, String(value));
  }
  const encoded = search.toString();
  return encoded ? `${url}?${encoded}` : url;
}

async function readBody(res: Response, key: V2OperationKey): Promise<unknown> {
  const text = await res.text();
  if (text.trim() === "") return undefined;
  if (!isJsonMediaType(res.headers.get("Content-Type"))) {
    throw new V2TransportError(
      key,
      res.status,
      "the response body is not JSON",
      retryAfterSecondsOf(res),
    );
  }
  try {
    return JSON.parse(text) as unknown;
  } catch {
    throw new V2TransportError(
      key,
      res.status,
      "the response body is not valid JSON",
      retryAfterSecondsOf(res),
    );
  }
}

/**
 * Performs one v2 request. The operation is chosen by its `METHOD /path`
 * literal; the options are inferred from the generated contract.
 *
 * An operation refused with `recent_second_factor_required` did nothing: the
 * person is asked for a code and the same request is sent once more. When they
 * close the dialog the refusal is thrown, saying that nothing changed.
 */
export async function v2<K extends V2OperationKey>(
  key: K,
  ...args: V2RequestArgs<K>
): Promise<V2Result<K>> {
  const session = captureSessionIdentity();
  try {
    return await requestV2(key, ...args);
  } catch (error) {
    if (
      !(error instanceof V2ProblemError) ||
      error.problemType !== "recent_second_factor_required"
    ) {
      throw error;
    }
    const options: CommonOptions = args[0] ?? {};
    const methods = error.problem.second_factor?.methods ?? [];
    const answered = await askForFreshSecondFactor(methods, options.signal);
    options.signal?.throwIfAborted();
    // The code was for the account that asked, never for one that replaced it.
    if (!isSessionIdentityCurrent(session)) throw new StaleApiRequestContextError();
    if (!answered) {
      error.message = t("web.auth.secondFactor.fresh.canceled");
      throw error;
    }
    // The captured access token may have been rotated while the dialog was open.
    const snapshot = options.profileContext;
    const accessToken = getAccessToken();
    const again =
      snapshot && accessToken
        ? [{ ...options, profileContext: { ...snapshot, accessToken } }]
        : args;
    return requestV2(key, ...(again as V2RequestArgs<K>));
  }
}

async function requestV2<K extends V2OperationKey>(
  key: K,
  ...args: V2RequestArgs<K>
): Promise<V2Result<K>> {
  const [method, route] = key.split(" ", 2) as [string, string];
  const options = (args[0] ?? {}) as CommonOptions & {
    headers?: Record<string, string | number | undefined>;
    path?: Record<string, string | number>;
    query?: Record<string, QueryValue>;
    body?: unknown;
    form?: Record<string, Blob | string | undefined>;
  };

  const headers: Record<string, string> = {
    Accept: "application/json",
    ...V2_CLIENT_HEADERS,
  };
  for (const [name, value] of Object.entries(options.headers ?? {})) {
    if (
      ["authorization", "x-profile-id", "x-profile-token", "x-device-id"].includes(
        name.toLowerCase(),
      )
    ) {
      throw new TypeError(`Session header ${name} must be supplied through the session client.`);
    }
    if (value !== undefined) headers[name] = String(value);
  }
  const init: RequestInit = { method, headers, signal: options.signal };
  if (options.keepalive) init.keepalive = true;
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(options.body);
  } else if (options.form !== undefined) {
    // The browser sets the multipart Content-Type and boundary itself.
    const form = new FormData();
    for (const [name, value] of Object.entries(options.form)) {
      if (value !== undefined) form.set(name, value);
    }
    init.body = form;
  }
  const snapshot = options.profileContext;
  if (snapshot) {
    headers["Authorization"] = `Bearer ${snapshot.accessToken}`;
    headers["X-Profile-Id"] = snapshot.profileId;
    headers["X-Profile-Token"] = snapshot.profileToken ?? "";
  }

  const url = buildUrl(route, options.path, options.query);
  const timeoutMs = options.timeoutMs ?? defaultTimeoutMs(method, key);
  if (timeoutMs === false) {
    return sendV2(key, url, init, snapshot, options);
  }
  return withV2Deadline(key, timeoutMs, options.signal, (signal) => {
    init.signal = signal;
    return sendV2(key, url, init, snapshot, options);
  });
}

/**
 * Runs one v2 exchange under a deadline: `send` gets a signal that aborts
 * after `timeoutMs` or when `callerSignal` does, and must finish reading the
 * response under it, since a server can send the headers and then stall. A
 * failure the deadline caused rejects with `V2TimeoutError`. Exposed for the
 * few callers that issue the fetch themselves (an explicit bearer token
 * outside the shared session).
 */
export async function withV2Deadline<T>(
  key: V2OperationKey,
  timeoutMs: number,
  callerSignal: AbortSignal | null | undefined,
  send: (signal: AbortSignal) => Promise<T>,
): Promise<T> {
  const deadline = startRequestDeadline(
    timeoutMs,
    () => new V2TimeoutError(key, timeoutMs),
    callerSignal,
  );
  try {
    return await send(deadline.signal);
  } catch (err) {
    // A network or abort failure after the deadline fired is the deadline's
    // doing; a server answer or a context change that arrived in time stands.
    if (
      deadline.expired &&
      !(
        err instanceof V2ProblemError ||
        err instanceof V2TransportError ||
        err instanceof StaleApiRequestContextError
      )
    ) {
      throw deadline.signal.reason;
    }
    throw err;
  } finally {
    deadline.dispose();
  }
}

async function sendV2<K extends V2OperationKey>(
  key: K,
  url: string,
  init: RequestInit,
  snapshot: ProfileRequestContextSnapshot | undefined,
  options: CommonOptions,
): Promise<V2Result<K>> {
  const { res, requestProfileId, requestProfileToken } = await fetchWithSession(
    url,
    init,
    snapshot,
    options.retryAuthentication !== false && !authExchangeOperations.has(key),
  );
  if (snapshot && !isProfileRequestContextCurrent(snapshot)) {
    throw new StaleApiRequestContextError();
  }

  try {
    const decoded = await decodeV2Response(key, res);
    options.onResponse?.(res);
    return decoded;
  } catch (err) {
    if (
      err instanceof V2ProblemError &&
      err.status === 403 &&
      err.problemType === "profile_verification_required"
    ) {
      reportProfileUnverified(requestProfileId, requestProfileToken, snapshot, options.pinPrompt);
    }
    throw err;
  }
}

/**
 * Decodes one v2 response for the operation `key`: the branded success body,
 * or a thrown `V2ProblemError` / `V2TransportError`. Exposed for the few
 * callers that must issue the fetch themselves (an explicit bearer token
 * outside the shared session) and still want contract-shaped answers.
 */
export async function decodeV2Response<K extends V2OperationKey>(
  key: K,
  res: Response,
): Promise<V2Result<K>> {
  if (res.ok) {
    const decoded = await readBody(res, key);
    return brand(decoded as SuccessOf<OperationOf<K>>);
  }

  const body = await readBody(res, key);
  if (!isProblem(body)) {
    throw new V2TransportError(
      key,
      res.status,
      "the error response is not a problem document",
      retryAfterSecondsOf(res),
    );
  }
  throw new V2ProblemError(
    key,
    body,
    retryAfterSecondsOf(res),
    res.headers.get("ETag"),
    res.headers,
  );
}
