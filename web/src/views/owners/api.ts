import { deleteJSON, getJSON, putJSON } from "../../api";
import type {
  OwnerClearResponse,
  OwnerSetRequest,
  OwnerSetResponse,
  OwnersListResponse,
} from "../../types.generated";

export function listOwners(): Promise<OwnersListResponse> {
  return getJSON<OwnersListResponse>("/api/owners");
}

export function setOwner(target: string, owner: string): Promise<OwnerSetResponse> {
  const body: OwnerSetRequest = { owner };
  return putJSON<OwnerSetResponse>(`/api/owners/${encodeURIComponent(target)}`, body);
}

export function clearOwner(target: string): Promise<OwnerClearResponse> {
  return deleteJSON<OwnerClearResponse>(`/api/owners/${encodeURIComponent(target)}`);
}
