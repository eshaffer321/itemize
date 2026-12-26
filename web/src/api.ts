import { type DoctorResponse, ErrCodeUnauthorized, type StatusResponse } from "./types.generated";

const API_TOKEN_STORAGE_KEY = "itemize.apiToken";

// "unread": defer to sessionStorage (initial load / reload).
// "set":    retain submitted token in memory even if sessionStorage later fails.
// "cleared": suppress stale sessionStorage reads if removeItem() failed.
type TokenState = { kind: "unread" } | { kind: "set"; token: string } | { kind: "cleared" };

const tokenListeners = new Set<() => void>();
let tokenState: TokenState = { kind: "unread" };

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly tokenRejected: boolean;

  constructor(status: number, code: string, message: string, opts?: { tokenRejected?: boolean }) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.tokenRejected = opts?.tokenRejected ?? false;
  }
}

export type TokenValidationResult = { ok: true; token: string } | { ok: false; error: string };

// Client-side checks mirror internal/api/server.go (printable ASCII without
// whitespace) and internal/api/middleware/auth.go (non-empty single token).
export function validateApiToken(raw: string): TokenValidationResult {
  const token = raw.trim();
  if (token.length === 0) {
    return { ok: false, error: "Enter an API token." };
  }
  if (/\s/.test(token)) {
    return { ok: false, error: "API token cannot contain whitespace." };
  }
  if (/[^\x21-\x7e]/.test(token)) {
    return {
      ok: false,
      error: "API token must contain only printable ASCII characters.",
    };
  }
  return { ok: true, token };
}

function notifyTokenChange(): void {
  for (const listener of tokenListeners) {
    listener();
  }
}

export function subscribeTokenChange(listener: () => void): () => void {
  tokenListeners.add(listener);
  return () => {
    tokenListeners.delete(listener);
  };
}

export function getStoredToken(): string | null {
  if (tokenState.kind === "set") {
    return tokenState.token;
  }
  if (tokenState.kind === "cleared") {
    return null;
  }
  let stored: string | null = null;
  try {
    const storage = globalThis.sessionStorage;
    stored = storage ? storage.getItem(API_TOKEN_STORAGE_KEY) : null;
  } catch {
    return null;
  }
  if (stored === null) {
    return null;
  }
  const checked = validateApiToken(stored);
  if (!checked.ok || checked.token !== stored) {
    return null;
  }
  return checked.token;
}

export function setStoredToken(raw: string): TokenValidationResult {
  const checked = validateApiToken(raw);
  if (!checked.ok) {
    return checked;
  }
  tokenState = { kind: "set", token: checked.token };
  try {
    globalThis.sessionStorage?.setItem(API_TOKEN_STORAGE_KEY, checked.token);
  } catch {
    // Keep the in-memory token active for this tab when sessionStorage write fails.
  }
  notifyTokenChange();
  return checked;
}

export function clearStoredToken(): void {
  try {
    const storage = globalThis.sessionStorage;
    if (storage) {
      storage.removeItem(API_TOKEN_STORAGE_KEY);
    }
    tokenState = { kind: "unread" };
  } catch {
    // Removal failed: suppress stale sessionStorage reads until a new token is set.
    tokenState = { kind: "cleared" };
  }
  notifyTokenChange();
}

export function isUnauthorizedError(err: unknown): err is ApiError {
  return err instanceof ApiError && err.status === 401 && err.code === ErrCodeUnauthorized;
}

function extractErrorFields(body: unknown): { code?: string; message?: string } {
  if (typeof body !== "object" || body === null) {
    return {};
  }
  const code =
    "code" in body && typeof body.code === "string" && body.code.length > 0 ? body.code : undefined;
  const message =
    "message" in body && typeof body.message === "string" && body.message.length > 0
      ? body.message
      : undefined;
  return { code, message };
}

async function parseApiError(res: Response, sentToken: boolean): Promise<ApiError> {
  const fallbackMessage = res.statusText ? `${res.status} ${res.statusText}` : `HTTP ${res.status}`;
  let code = "";
  let message = fallbackMessage;
  try {
    const fields = extractErrorFields(await res.json());
    code = fields.code ?? "";
    message = fields.message ?? fallbackMessage;
  } catch {
    // Non-JSON error response (e.g. proxy HTML or empty body): use HTTP fallback.
  }
  const tokenRejected = sentToken && res.status === 401 && code === ErrCodeUnauthorized;
  return new ApiError(res.status, code, message, { tokenRejected });
}

export type RequestMethod = "GET" | "POST" | "PUT" | "DELETE";

export interface RequestOptions {
  method?: RequestMethod;
  body?: unknown;
  signal?: AbortSignal;
  allowEmpty?: boolean;
}

export type MutationOptions = Omit<RequestOptions, "method" | "body">;

export type DeleteOptions = Omit<RequestOptions, "method">;

// The only module that calls fetch. Views import typed functions from here.
export async function requestJSON<T>(path: string, opts?: RequestOptions): Promise<T> {
  const method = opts?.method ?? "GET";
  const sentToken = getStoredToken();
  const headers: Record<string, string> = { Accept: "application/json" };
  if (sentToken !== null) {
    headers.Authorization = `Bearer ${sentToken}`;
  }
  const init: RequestInit = { headers };
  if (method !== "GET") {
    init.method = method;
  }
  // internal/api/handlers/base.go DecodeJSONBody rejects missing Content-Type
  // with 415 even when allowEmpty is true, so always send JSON on POST/PUT.
  if (method === "POST" || method === "PUT") {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts?.body !== undefined ? opts.body : {});
  } else if (opts?.body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  if (opts?.signal !== undefined) {
    init.signal = opts.signal;
  }
  const res = await fetch(path, init);
  if (!res.ok) {
    const err = await parseApiError(res, sentToken !== null);
    if (err.tokenRejected && getStoredToken() === sentToken) {
      clearStoredToken();
    }
    throw err;
  }
  if (res.status === 204 || res.status === 205) {
    return undefined as T;
  }
  if (opts?.allowEmpty) {
    const text = await res.text();
    return (text.trim() === "" ? undefined : JSON.parse(text)) as T;
  }
  return (await res.json()) as T;
}

export function getJSON<T>(path: string, opts?: MutationOptions): Promise<T> {
  return requestJSON<T>(path, opts ? { ...opts, method: "GET" } : undefined);
}

export function postJSON<T>(path: string, body?: unknown, opts?: MutationOptions): Promise<T> {
  return requestJSON<T>(path, { ...opts, method: "POST", body });
}

export function putJSON<T>(path: string, body?: unknown, opts?: MutationOptions): Promise<T> {
  return requestJSON<T>(path, { ...opts, method: "PUT", body });
}

export function deleteJSON<T>(path: string, opts?: DeleteOptions): Promise<T> {
  return requestJSON<T>(path, { ...opts, method: "DELETE" });
}

export function getStatus(): Promise<StatusResponse> {
  return getJSON<StatusResponse>("/api/status");
}

export function getDoctor(opts?: { offline?: boolean }): Promise<DoctorResponse> {
  const path = opts?.offline === false ? "/api/doctor?offline=false" : "/api/doctor";
  return getJSON<DoctorResponse>(path);
}
