import { deleteJSON, getJSON, postJSON, putJSON } from "../../api";
import type {
  AuthFlowResponse,
  AuthStatusResponse,
  CancelAuthFlowResponse,
  CancelConnectFlowResponse,
  ConnectFlowResponse,
  ConnectTargetsResponse,
  DisconnectAuthResponse,
  DisconnectConnectResponse,
  LocalDiscoverResponse,
  ProvidersResponse,
  SaveAPIKeyRequest,
  SaveAPIKeyResponse,
  SelectLocalRequest,
  SelectLocalResponse,
  SetActiveAuthRequest,
  SetActiveAuthResponse,
  StartAuthRequest,
  StartAuthResponse,
  StartConnectRequest,
} from "../../types.generated";

export function listConnectTargets(): Promise<ConnectTargetsResponse> {
  return getJSON<ConnectTargetsResponse>("/api/connect/targets");
}

export function startConnect(
  target: string,
  req?: StartConnectRequest,
): Promise<ConnectFlowResponse> {
  return postJSON<ConnectFlowResponse>(
    `/api/connect/${encodeURIComponent(target)}/start`,
    req ?? {},
  );
}

export function getConnectFlow(flowId: string, signal?: AbortSignal): Promise<ConnectFlowResponse> {
  return getJSON<ConnectFlowResponse>(
    `/api/connect/flows/${encodeURIComponent(flowId)}`,
    signal ? { signal } : undefined,
  );
}

export function cancelConnectFlow(flowId: string): Promise<CancelConnectFlowResponse> {
  return deleteJSON<CancelConnectFlowResponse>(`/api/connect/flows/${encodeURIComponent(flowId)}`);
}

export function disconnectTarget(
  target: string,
  account?: string,
): Promise<DisconnectConnectResponse> {
  const trimmed = account?.trim();
  const query = trimmed ? `?account=${encodeURIComponent(trimmed)}` : "";
  return deleteJSON<DisconnectConnectResponse>(
    `/api/connect/${encodeURIComponent(target)}${query}`,
  );
}

export function getAuthStatus(): Promise<AuthStatusResponse> {
  return getJSON<AuthStatusResponse>("/api/auth/status");
}

export function startAuth(provider: string, req?: StartAuthRequest): Promise<StartAuthResponse> {
  return postJSON<StartAuthResponse>(`/api/auth/${encodeURIComponent(provider)}/start`, req ?? {});
}

export function getAuthFlow(flowId: string, signal?: AbortSignal): Promise<AuthFlowResponse> {
  return getJSON<AuthFlowResponse>(
    `/api/auth/flows/${encodeURIComponent(flowId)}`,
    signal ? { signal } : undefined,
  );
}

export function cancelAuthFlow(flowId: string): Promise<CancelAuthFlowResponse> {
  return deleteJSON<CancelAuthFlowResponse>(`/api/auth/flows/${encodeURIComponent(flowId)}`);
}

export function disconnectAuth(provider: string): Promise<DisconnectAuthResponse> {
  return deleteJSON<DisconnectAuthResponse>(`/api/auth/${encodeURIComponent(provider)}`);
}

export function discoverLocalLLMs(): Promise<LocalDiscoverResponse> {
  return getJSON<LocalDiscoverResponse>("/api/auth/local/discover");
}

export function selectLocalLLM(req: SelectLocalRequest): Promise<SelectLocalResponse> {
  return postJSON<SelectLocalResponse>("/api/auth/local/select", req);
}

export function saveAPIKey(req: SaveAPIKeyRequest): Promise<SaveAPIKeyResponse> {
  return postJSON<SaveAPIKeyResponse>("/api/auth/api-key", req);
}

export function setActiveAuth(req: SetActiveAuthRequest): Promise<SetActiveAuthResponse> {
  return putJSON<SetActiveAuthResponse>("/api/auth/active", req);
}

export function listProviders(): Promise<ProvidersResponse> {
  return getJSON<ProvidersResponse>("/api/providers");
}
