// The only module that calls fetch. Views import typed functions from here.
export async function getJSON<T>(path: string): Promise<T> {
  const res = await fetch(path, { headers: { Accept: "application/json" } });
  if (!res.ok) throw new Error(`${path}: ${res.status} ${res.statusText}`);
  return (await res.json()) as T;
}

// Shape is intentionally loose until we type it from internal/api/dto.
export const getStatus = () => getJSON<Record<string, unknown>>("/api/status");
