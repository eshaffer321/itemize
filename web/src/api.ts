import type { DoctorResponse, StatusResponse } from "./types.generated";

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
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

async function parseApiError(res: Response): Promise<ApiError> {
  const fallbackMessage = res.statusText ? `${res.status} ${res.statusText}` : `HTTP ${res.status}`;
  try {
    const fields = extractErrorFields(await res.json());
    return new ApiError(res.status, fields.code ?? "", fields.message ?? fallbackMessage);
  } catch {
    return new ApiError(res.status, "", fallbackMessage);
  }
}

// The only module that calls fetch. Views import typed functions from here.
export async function getJSON<T>(path: string): Promise<T> {
  const res = await fetch(path, { headers: { Accept: "application/json" } });
  if (!res.ok) {
    throw await parseApiError(res);
  }
  return (await res.json()) as T;
}

export function getStatus(): Promise<StatusResponse> {
  return getJSON<StatusResponse>("/api/status");
}

export function getDoctor(opts?: { offline?: boolean }): Promise<DoctorResponse> {
  const path = opts?.offline === false ? "/api/doctor?offline=false" : "/api/doctor";
  return getJSON<DoctorResponse>(path);
}
