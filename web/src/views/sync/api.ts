import { deleteJSON, getJSON, postJSON } from "../../api";
import type {
  ActiveSyncsResponse,
  AllSyncsResponse,
  ApplySyncProposalRequest,
  ApplySyncProposalResponse,
  MessageResponse,
  ProvidersResponse,
  StartMultiSyncRequest,
  StartSyncRequest,
  StartSyncResponse,
  SyncJobResponse,
  SyncRunListResponse,
} from "../../types.generated";

export interface ListRunsParams {
  provider?: string;
  dry_run?: boolean;
  limit?: number;
  offset?: number;
}

export function listProviders(): Promise<ProvidersResponse> {
  return getJSON<ProvidersResponse>("/api/providers");
}

export function startSync(req: StartSyncRequest): Promise<StartSyncResponse> {
  return postJSON<StartSyncResponse>("/api/sync", req);
}

export function startMultiSync(req: StartMultiSyncRequest): Promise<StartSyncResponse> {
  return postJSON<StartSyncResponse>("/api/sync/all", req);
}

export function listSyncJobs(signal?: AbortSignal): Promise<AllSyncsResponse> {
  return getJSON<AllSyncsResponse>("/api/sync", signal ? { signal } : undefined);
}

export function listActiveSyncJobs(signal?: AbortSignal): Promise<ActiveSyncsResponse> {
  return getJSON<ActiveSyncsResponse>("/api/sync/active", signal ? { signal } : undefined);
}

export function getSyncJob(jobId: string, signal?: AbortSignal): Promise<SyncJobResponse> {
  return getJSON<SyncJobResponse>(
    `/api/sync/${encodeURIComponent(jobId)}`,
    signal ? { signal } : undefined,
  );
}

export function cancelSyncJob(jobId: string): Promise<MessageResponse> {
  return deleteJSON<MessageResponse>(`/api/sync/${encodeURIComponent(jobId)}`);
}

export function applySyncProposal(
  jobId: string,
  req: ApplySyncProposalRequest,
): Promise<ApplySyncProposalResponse> {
  return postJSON<ApplySyncProposalResponse>(`/api/sync/${encodeURIComponent(jobId)}/apply`, req);
}

export function listRuns(
  params?: ListRunsParams,
  signal?: AbortSignal,
): Promise<SyncRunListResponse> {
  const search = new URLSearchParams();
  const provider = params?.provider?.trim();
  if (provider) {
    search.set("provider", provider);
  }
  if (params?.dry_run !== undefined) {
    search.set("dry_run", String(params.dry_run));
  }
  if (params?.limit !== undefined) {
    search.set("limit", String(params.limit));
  }
  if (params?.offset !== undefined) {
    search.set("offset", String(params.offset));
  }
  const qs = search.toString();
  return getJSON<SyncRunListResponse>(
    qs ? `/api/runs?${qs}` : "/api/runs",
    signal ? { signal } : undefined,
  );
}
