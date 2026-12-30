import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  ErrCodeForbidden,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type OwnerClearResponse,
  type OwnerSetResponse,
  type OwnersListResponse,
} from "../../types.generated";

let dispose: (() => void) | undefined;

const sampleOwners: OwnersListResponse = {
  household: {
    id: "hh-1",
    name: "Household Alpha",
    shared_value: "Shared",
    members: [
      {
        id: "user-1",
        name: "Alex Example",
        display_name: "Alex",
        email: "alex@example.com",
        label: "Alex (alex@example.com)",
        config_value: "Alex",
      },
      {
        id: "user-2",
        name: "Jordan Example",
        display_name: "Jordan",
        email: "jordan@example.com",
        label: "Jordan (jordan@example.com)",
        config_value: "Jordan",
      },
    ],
  },
  mappings: [
    {
      provider: "walmart",
      target: "walmart",
      display_name: "Walmart",
      configured_owner: "Alex",
      resolved_label: "Alex (alex@example.com)",
      resolved_user_id: "user-1",
      is_shared: false,
      status: "ok",
    },
    {
      provider: "costco",
      target: "costco",
      display_name: "Costco (default fallback)",
      configured_owner: "Shared",
      resolved_label: "Shared",
      is_shared: true,
      status: "ok",
    },
    {
      provider: "amazon",
      account: "partner",
      target: "amazon:partner",
      display_name: "Amazon (partner)",
      configured_owner: "UnknownPerson",
      is_shared: false,
      status: "invalid",
      error: 'unknown Monarch owner "UnknownPerson"',
    },
    {
      provider: "target",
      target: "target",
      display_name: "Target (default fallback)",
      is_shared: false,
      status: "unset",
    },
  ],
};

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
}

function trackedJsonResponse(
  body: unknown,
  status = 200,
  statusText = "OK",
): { response: Response; bodyParsed: Promise<void> } {
  const response = jsonResponse(body, status, statusText);
  const readJson = response.json.bind(response);
  let resolveParsed!: () => void;
  const bodyParsed = new Promise<void>((resolve) => {
    resolveParsed = resolve;
  });
  vi.spyOn(response, "json").mockImplementation(async () => {
    try {
      return await readJson();
    } finally {
      // Zero-delay macrotask boundary (not a sleep) so the full microtask chain
      // (mock wrapper -> requestJSON -> view handler) drains before bodyParsed resolves.
      const channel = new MessageChannel();
      channel.port1.onmessage = () => {
        channel.port1.close();
        channel.port2.close();
        resolveParsed();
      };
      channel.port2.postMessage(null);
    }
  });
  return { response, bodyParsed };
}

function mountOwners(): HTMLDivElement {
  navigate("/owners", { replace: true });
  flush();
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function findRow(container: HTMLElement, target: string): HTMLTableRowElement | undefined {
  return Array.from(container.querySelectorAll<HTMLTableRowElement>(".owners-table tbody tr")).find(
    (tr) => tr.querySelector(".owner-target-key")?.textContent === target,
  );
}

function mustFindRow(container: HTMLElement, target: string): HTMLTableRowElement {
  const row = findRow(container, target);
  if (!row) {
    throw new Error(`row not found: ${target}`);
  }
  return row;
}

function findButton(container: ParentNode, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll("button")).find((b) => b.textContent === text);
}

function mustFindButton(container: ParentNode, text: string): HTMLButtonElement {
  const btn = findButton(container, text);
  if (!btn) {
    throw new Error(`button not found: ${text}`);
  }
  return btn;
}

function mustSelect(row: HTMLTableRowElement): HTMLSelectElement {
  const select = row.querySelector<HTMLSelectElement>("select");
  if (!select) {
    throw new Error("select not found in row");
  }
  return select;
}

function submitToken(container: HTMLElement, value: string): void {
  const input = container.querySelector<HTMLInputElement>('input[name="api_token"]');
  const form = container.querySelector<HTMLFormElement>("form");
  expect(input).not.toBeNull();
  expect(form).not.toBeNull();
  if (!input || !form) return;
  input.value = value;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  flush();
  form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  flush();
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
  navigate("/", { replace: true });
  flush();
});

describe("OwnersView", () => {
  it("renders household members, Shared option, mapping statuses, and active nav link", async () => {
    let resolveOwners!: (res: Response) => void;
    const ownersPending = new Promise<Response>((resolve) => {
      resolveOwners = resolve;
    });
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/owners") return ownersPending;
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Loading household owners…");
    });

    resolveOwners(jsonResponse(sampleOwners));

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading household owners…");
      expect(container.textContent).toContain("Household Alpha");
      expect(container.textContent).toContain("2 members");
      expect(container.textContent).toContain("Alex (alex@example.com)");
      expect(container.textContent).toContain("Jordan (jordan@example.com)");
      expect(container.textContent).toContain('unknown Monarch owner "UnknownPerson"');
    });

    const ownersNav = container.querySelector('nav[aria-label="Primary"] a[href="/owners"]');
    expect(ownersNav?.getAttribute("aria-current")).toBe("page");
    expect(ownersNav?.textContent).toBe("Owners");

    const walmartRow = mustFindRow(container, "walmart");
    const costcoRow = mustFindRow(container, "costco");
    const amazonRow = mustFindRow(container, "amazon:partner");
    const targetRow = mustFindRow(container, "target");

    expect(walmartRow.querySelector(".badge-ok")?.textContent).toBe("Mapped");
    expect(costcoRow.querySelector(".badge-ok")?.textContent).toBe("Shared");
    expect(amazonRow.querySelector(".badge-fail")?.textContent).toBe("Invalid");
    expect(targetRow.querySelector(".badge-muted")?.textContent).toBe("Unset");

    // Save is disabled when unchanged or unset; Clear is disabled when unset.
    expect(mustFindButton(walmartRow, "Save").disabled).toBe(true);
    expect(mustFindButton(walmartRow, "Clear").disabled).toBe(false);
    expect(mustFindButton(targetRow, "Save").disabled).toBe(true);
    expect(mustFindButton(targetRow, "Clear").disabled).toBe(true);

    // Dropdown includes members + Shared.
    const options = Array.from(targetRow.querySelectorAll("option")).map((o) => ({
      value: o.value,
      label: o.textContent,
    }));
    expect(options).toEqual([
      { value: "", label: "— Select owner —" },
      { value: "Alex", label: "Alex (alex@example.com)" },
      { value: "Jordan", label: "Jordan (jordan@example.com)" },
      { value: "Shared", label: "Shared" },
    ]);

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith("/api/owners", {
      headers: { Accept: "application/json" },
    });
  });

  it("saves an owner via PUT with encoded target and clears via DELETE (including base fallback refresh)", async () => {
    let listCalls = 0;
    const updatedAfterClear: OwnersListResponse = {
      ...sampleOwners,
      mappings: sampleOwners.mappings.map((m) =>
        m.target === "amazon:partner"
          ? {
              ...m,
              configured_owner: "Alex",
              resolved_label: "Alex (alex@example.com)",
              resolved_user_id: "user-1",
              is_shared: false,
              status: "ok",
              error: undefined,
            }
          : m,
      ),
    };
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/owners" && !init?.method) {
        listCalls++;
        return Promise.resolve(jsonResponse(listCalls === 1 ? sampleOwners : updatedAfterClear));
      }
      if (url === "/api/owners/amazon%3Apartner") {
        if (init?.method === "PUT") {
          expect(init.body).toBe(JSON.stringify({ owner: "Jordan" }));
          return Promise.resolve(
            jsonResponse({
              target: "amazon:partner",
              provider: "amazon",
              account: "partner",
              configured_owner: "Jordan",
              resolved_label: "Jordan (jordan@example.com)",
              resolved_user_id: "user-2",
              is_shared: false,
            } satisfies OwnerSetResponse),
          );
        }
        if (init?.method === "DELETE") {
          return Promise.resolve(
            jsonResponse({
              target: "amazon:partner",
              provider: "amazon",
              account: "partner",
              cleared: true,
              effective_owner: "Alex",
            } satisfies OwnerClearResponse),
          );
        }
      }
      if (url === "/api/owners/walmart" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({
            target: "walmart",
            provider: "walmart",
            cleared: true,
          } satisfies OwnerClearResponse),
        );
      }
      throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "amazon:partner")).toBeDefined();
    });

    // Save Jordan on amazon:partner (encoded colon).
    const amazonRow = mustFindRow(container, "amazon:partner");
    const select = mustSelect(amazonRow);
    select.value = "Jordan";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    const saveBtn = mustFindButton(amazonRow, "Save");
    expect(saveBtn.disabled).toBe(false);
    saveBtn.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Saved owner for Amazon (partner): Jordan (jordan@example.com).",
      );
      const updatedAmazon = mustFindRow(container, "amazon:partner");
      expect(updatedAmazon.querySelector(".badge-ok")?.textContent).toBe("Mapped");
      expect(updatedAmazon.textContent).not.toContain('unknown Monarch owner "UnknownPerson"');
    });

    // Clear walmart with no base fallback -> immediately unset without extra GET.
    mustFindButton(mustFindRow(container, "walmart"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(mustFindRow(container, "walmart").querySelector(".badge-muted")?.textContent).toBe(
        "Unset",
      );
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Cleared owner for Walmart.",
      );
      expect(listCalls).toBe(1);
    });

    // Clear amazon:partner with base fallback -> refreshes list and resolves Alex.
    mustFindButton(mustFindRow(container, "amazon:partner"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(2);
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        'base fallback "Alex" is active',
      );
      expect(mustFindRow(container, "amazon:partner").textContent).toContain(
        "Alex (alex@example.com)",
      );
    });
  });

  it.each(["PUT", "DELETE"] as const)(
    "switches to read-only fallback on 403 Forbidden for %s while keeping rows visible",
    async (method) => {
      const fetchMock = vi.fn((url: string, init?: RequestInit) => {
        if (url === "/api/owners") return Promise.resolve(jsonResponse(sampleOwners));
        if (url === "/api/owners/walmart" && init?.method === method) {
          return Promise.resolve(
            jsonResponse(
              {
                code: ErrCodeForbidden,
                message: "owner mutations are only allowed on loopback binds",
              },
              403,
              "Forbidden",
            ),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      });
      vi.stubGlobal("fetch", fetchMock);

      const container = mountOwners();
      await vi.waitFor(() => {
        flush();
        expect(findRow(container, "walmart")).toBeDefined();
      });

      const initialWalmart = mustFindRow(container, "walmart");
      if (method === "PUT") {
        const select = mustSelect(initialWalmart);
        select.value = "Jordan";
        select.dispatchEvent(new Event("change", { bubbles: true }));
        flush();
        mustFindButton(initialWalmart, "Save").click();
      } else {
        mustFindButton(initialWalmart, "Clear").click();
      }
      flush();

      await vi.waitFor(() => {
        flush();
        const notice = container.querySelector('[role="status"]');
        expect(notice?.textContent).toContain("Read-only mode");
        expect(notice?.textContent).toContain("loopback binds");
        expect(notice?.textContent).toContain("Existing mappings remain visible.");
        expect(container.querySelector('[role="alert"]')).toBeNull();
      });

      // All rows remain visible, editing controls are disabled, and Refresh stays enabled.
      const walmartRow = mustFindRow(container, "walmart");
      expect(walmartRow.textContent).toContain("Alex (alex@example.com)");
      expect(mustSelect(walmartRow).disabled).toBe(true);
      expect(mustFindButton(walmartRow, "Save").disabled).toBe(true);
      expect(mustFindButton(walmartRow, "Clear").disabled).toBe(true);
      expect(mustFindButton(container, "Refresh").disabled).toBe(false);
    },
  );

  it("shows Monarch auth alert on 502 monarch_auth_failed without clearing local API token and recovers on Retry", async () => {
    const token = "owners-token-0123456789abcdef01";
    window.sessionStorage.setItem("itemize.apiToken", token);
    let attempts = 0;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/owners" && !init?.method) {
        attempts++;
        if (attempts === 1) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
              502,
              "Bad Gateway",
            ),
          );
        }
        return Promise.resolve(jsonResponse(sampleOwners));
      }
      if (url === "/api/owners/walmart" && init?.method === "PUT") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeMonarchAuthFailed, message: "Monarch token expired during save" },
            502,
            "Bad Gateway",
          ),
        );
      }
      throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("Monarch authentication failed");
      expect(alert?.textContent).toContain("Monarch session expired");
      expect(container.querySelector("form")).toBeNull();
      expect(findButton(container, "Clear token")).toBeDefined();
    });
    expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);

    // Retry recovers and unmounts alert.
    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(findRow(container, "walmart")).toBeDefined();
    });

    // 502 monarch_auth_failed on PUT also keeps rows visible and keeps local API token.
    const walmartRow = mustFindRow(container, "walmart");
    const select = mustSelect(walmartRow);
    select.value = "Jordan";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    mustFindButton(walmartRow, "Save").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch token expired during save",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findRow(container, "walmart")).toBeDefined();
      expect(container.querySelector("form")).toBeNull();
    });
  });

  it("handles 503 service unavailable gracefully and recovers on Retry", async () => {
    let attempts = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/owners") {
          attempts++;
          if (attempts === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeServiceUnavailable, message: "owners service is not configured" },
                503,
                "Service Unavailable",
              ),
            );
          }
          return Promise.resolve(jsonResponse(sampleOwners));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Owners unavailable: owners service is not configured",
      );
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });

    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')).toBeNull();
      expect(container.textContent).toContain("Household Alpha");
    });
  });

  it("propagates 401 unauthorized from GET and PUT to TokenPrompt and remounts cleanly", async () => {
    const oldToken = "old-owners-token-0123456789abcd";
    const midToken = "mid-owners-token-0123456789abcd";
    const newToken = "new-owners-token-0123456789abcd";
    window.sessionStorage.setItem("itemize.apiToken", oldToken);
    let getCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const auth = (init?.headers as Record<string, string> | undefined)?.Authorization;
        if (url === "/api/owners" && !init?.method) {
          getCalls++;
          if (auth === `Bearer ${oldToken}`) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeUnauthorized, message: "authentication required" },
                401,
                "Unauthorized",
              ),
            );
          }
          if (auth === `Bearer ${midToken}` || auth === `Bearer ${newToken}`) {
            return Promise.resolve(jsonResponse(sampleOwners));
          }
        }
        if (
          url === "/api/owners/walmart" &&
          init?.method === "PUT" &&
          auth === `Bearer ${midToken}`
        ) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(getCalls).toBe(1);
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, midToken);

    await vi.waitFor(() => {
      flush();
      expect(getCalls).toBe(2);
      expect(container.querySelector("form")).toBeNull();
      expect(findRow(container, "walmart")).toBeDefined();
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(midToken);
    });

    const walmartRow = mustFindRow(container, "walmart");
    const select = mustSelect(walmartRow);
    select.value = "Shared";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    mustFindButton(walmartRow, "Save").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, newToken);

    await vi.waitFor(() => {
      flush();
      expect(getCalls).toBe(3);
      expect(container.querySelector("form")).toBeNull();
      expect(container.textContent).toContain("Household Alpha");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(newToken);
    });
  });

  it("discards stale GET response that resolves after a PUT succeeds and renders empty targets", async () => {
    let resolveStaleList!: (res: Response) => void;
    const staleListPending = new Promise<Response>((resolve) => {
      resolveStaleList = resolve;
    });
    let listCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        if (url === "/api/owners" && !init?.method) {
          listCalls++;
          if (listCalls === 1) return Promise.resolve(jsonResponse(sampleOwners));
          if (listCalls === 2) return staleListPending;
          return Promise.resolve(
            jsonResponse({
              household: { ...sampleOwners.household, members: [] },
              mappings: [],
            } satisfies OwnersListResponse),
          );
        }
        if (url === "/api/owners/walmart" && init?.method === "PUT") {
          return Promise.resolve(
            jsonResponse({
              target: "walmart",
              provider: "walmart",
              configured_owner: "Jordan",
              resolved_label: "Jordan (jordan@example.com)",
              resolved_user_id: "user-2",
              is_shared: false,
            } satisfies OwnerSetResponse),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "walmart")).toBeDefined();
    });

    // Start slow refresh, then complete PUT before it resolves.
    mustFindButton(container, "Refresh").click();
    flush();

    const walmartRow = mustFindRow(container, "walmart");
    const select = mustSelect(walmartRow);
    select.value = "Jordan";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    mustFindButton(walmartRow, "Save").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(mustFindRow(container, "walmart").textContent).toContain(
        "Jordan (jordan@example.com)",
      );
    });

    const staleResp = trackedJsonResponse(sampleOwners);
    resolveStaleList(staleResp.response);
    await staleResp.bodyParsed;
    flush();

    // Stale list payload must NOT revert Walmart's current owner cell back to Alex.
    const latestWalmart = mustFindRow(container, "walmart");
    const ownerCell = latestWalmart.querySelectorAll("td")[2]?.textContent;
    expect(ownerCell).toContain("Jordan (jordan@example.com)");
    expect(ownerCell).not.toContain("Alex (alex@example.com)");
    expect(mustSelect(latestWalmart).value).toBe("Jordan");

    // Refresh returning empty targets shows empty state cleanly.
    mustFindButton(container, "Refresh").click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No retail targets configured yet.");
    });
  });

  it("patches fallback owner on clear, reschedules reload if superseded by another mutation, and handles failed post-clear reload", async () => {
    let resolveSupersededReload!: (res: Response) => void;
    const supersededReloadPending = new Promise<Response>((resolve) => {
      resolveSupersededReload = resolve;
    });
    let listCalls = 0;

    const afterBothMutations: OwnersListResponse = {
      ...sampleOwners,
      mappings: sampleOwners.mappings.map((m) => {
        if (m.target === "amazon:partner") {
          return {
            ...m,
            configured_owner: "Alex",
            resolved_label: "Alex (alex@example.com)",
            resolved_user_id: "user-1",
            is_shared: false,
            status: "ok",
            error: undefined,
          };
        }
        if (m.target === "walmart") {
          return {
            ...m,
            configured_owner: "Jordan",
            resolved_label: "Jordan (jordan@example.com)",
            resolved_user_id: "user-2",
            is_shared: false,
            status: "ok",
            error: undefined,
          };
        }
        return m;
      }),
    };

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        if (url === "/api/owners" && !init?.method) {
          listCalls++;
          if (listCalls === 1) return Promise.resolve(jsonResponse(sampleOwners));
          if (listCalls === 2) return supersededReloadPending;
          if (listCalls === 3) return Promise.resolve(jsonResponse(afterBothMutations));
          return Promise.resolve(
            jsonResponse(
              { code: "bad_gateway", message: "Monarch down after clear" },
              502,
              "Bad Gateway",
            ),
          );
        }
        if (url === "/api/owners/amazon%3Apartner" && init?.method === "DELETE") {
          return Promise.resolve(
            jsonResponse({
              target: "amazon:partner",
              provider: "amazon",
              account: "partner",
              cleared: true,
              effective_owner: "Alex",
            } satisfies OwnerClearResponse),
          );
        }
        if (url === "/api/owners/walmart" && init?.method === "PUT") {
          return Promise.resolve(
            jsonResponse({
              target: "walmart",
              provider: "walmart",
              configured_owner: "Jordan",
              resolved_label: "Jordan (jordan@example.com)",
              resolved_user_id: "user-2",
              is_shared: false,
            } satisfies OwnerSetResponse),
          );
        }
        if (url === "/api/owners/costco" && init?.method === "DELETE") {
          return Promise.resolve(
            jsonResponse({
              target: "costco",
              provider: "costco",
              cleared: true,
              effective_owner: "Alex",
            } satisfies OwnerClearResponse),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "amazon:partner")).toBeDefined();
    });

    // Clear amazon:partner -> immediately swaps out deleted override while reload (call 2) hangs.
    mustFindButton(mustFindRow(container, "amazon:partner"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(2);
      const amazonRow = mustFindRow(container, "amazon:partner");
      expect(amazonRow.querySelector(".badge-muted")?.textContent).toBe("Fallback");
      expect(amazonRow.querySelectorAll("td")[2]?.textContent).toContain("Alex");
      expect(amazonRow.textContent).not.toContain("UnknownPerson");
      expect(mustSelect(amazonRow).value).toBe("Alex");
    });

    // Saving walmart while call 2 is in flight bumps listSeq and triggers call 3 for the owed reload.
    const walmartRow = mustFindRow(container, "walmart");
    const select = mustSelect(walmartRow);
    select.value = "Jordan";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    mustFindButton(walmartRow, "Save").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(3);
      expect(mustFindRow(container, "amazon:partner").querySelector(".badge-ok")?.textContent).toBe(
        "Mapped",
      );
      expect(
        mustFindRow(container, "amazon:partner").querySelectorAll("td")[2]?.textContent,
      ).toContain("Alex (alex@example.com)");
      expect(mustFindRow(container, "walmart").querySelectorAll("td")[2]?.textContent).toContain(
        "Jordan (jordan@example.com)",
      );
    });

    const staleReload = trackedJsonResponse(sampleOwners);
    resolveSupersededReload(staleReload.response);
    await staleReload.bodyParsed;
    flush();

    expect(mustFindRow(container, "amazon:partner").textContent).not.toContain("UnknownPerson");

    // Failed post-clear reload still displays fallback owner instead of deleted Shared override.
    mustFindButton(mustFindRow(container, "costco"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(4);
      const costcoRow = mustFindRow(container, "costco");
      expect(costcoRow.querySelector(".badge-muted")?.textContent).toBe("Fallback");
      expect(costcoRow.querySelectorAll("td")[2]?.textContent).toContain("Alex");
      expect(costcoRow.querySelectorAll("td")[2]?.textContent).not.toContain("Shared");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch down after clear",
      );
    });
  });

  it("uses update wording for PUT action errors rather than load wording", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        if (url === "/api/owners" && !init?.method) {
          return Promise.resolve(jsonResponse(sampleOwners));
        }
        if (url === "/api/owners/walmart" && init?.method === "PUT") {
          return Promise.resolve(
            jsonResponse({ code: "bad_request", message: "invalid owner" }, 400, "Bad Request"),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "walmart")).toBeDefined();
    });

    const walmartRow = mustFindRow(container, "walmart");
    const select = mustSelect(walmartRow);
    select.value = "Jordan";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    mustFindButton(walmartRow, "Save").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toBe(
        "Could not update household owner: invalid owner",
      );
    });
  });

  it("handles DELETE non-403 errors by preserving row state and propagates DELETE 401 to TokenPrompt", async () => {
    const oldToken = "del-old-owners-token-0123456789";
    const newToken = "del-new-owners-token-0123456789";
    window.sessionStorage.setItem("itemize.apiToken", oldToken);
    let deleteCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const auth = (init?.headers as Record<string, string> | undefined)?.Authorization;
        if (url === "/api/owners" && !init?.method) {
          return Promise.resolve(jsonResponse(sampleOwners));
        }
        if (
          url === "/api/owners/walmart" &&
          init?.method === "DELETE" &&
          auth === `Bearer ${oldToken}`
        ) {
          deleteCalls++;
          if (deleteCalls === 1) {
            return Promise.resolve(
              jsonResponse({ code: "internal_error", message: "clear failed" }, 500, "Error"),
            );
          }
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        throw new Error(`unexpected fetch call: ${init?.method ?? "GET"} ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "walmart")).toBeDefined();
    });

    // Non-403 DELETE error shows actionBanner and keeps the existing owner row unchanged.
    mustFindButton(mustFindRow(container, "walmart"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toBe(
        "Could not update household owner: clear failed",
      );
      const walmartRow = mustFindRow(container, "walmart");
      expect(walmartRow.querySelectorAll("td")[2]?.textContent).toContain(
        "Alex (alex@example.com)",
      );
      expect(mustSelect(walmartRow).value).toBe("Alex");
    });

    // 401 on DELETE clears the stored token, shows TokenPrompt, and remounts cleanly after unlocking.
    mustFindButton(mustFindRow(container, "walmart"), "Clear").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(deleteCalls).toBe(2);
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, newToken);

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("form")).toBeNull();
      expect(findRow(container, "walmart")).toBeDefined();
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(newToken);
    });
  });

  it("styles per-row Save as quiet secondary when untouched and promotes to primary only when dirty", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/owners") {
          return Promise.resolve(jsonResponse(sampleOwners));
        }
        throw new Error(`unexpected fetch: ${url}`);
      }),
    );

    const container = mountOwners();
    await vi.waitFor(() => {
      flush();
      expect(findRow(container, "walmart")).toBeDefined();
    });

    const walmartRow = mustFindRow(container, "walmart");
    const costcoRow = mustFindRow(container, "costco");
    const walmartSave = mustFindButton(walmartRow, "Save");
    const costcoSave = mustFindButton(costcoRow, "Save");

    // Untouched rows render quiet disabled secondary Save buttons.
    expect(walmartSave.disabled).toBe(true);
    expect(walmartSave.classList.contains("btn-secondary")).toBe(true);
    expect(walmartSave.classList.contains("btn-primary")).toBe(false);
    expect(costcoSave.disabled).toBe(true);
    expect(costcoSave.classList.contains("btn-secondary")).toBe(true);

    // Modifying Walmart's select promotes ONLY Walmart's Save to enabled btn-primary.
    const select = walmartRow.querySelector("select") as HTMLSelectElement;
    select.value = "Shared";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    expect(walmartSave.disabled).toBe(false);
    expect(walmartSave.classList.contains("btn-primary")).toBe(true);
    expect(walmartRow.classList.contains("owner-row-dirty")).toBe(true);
    expect(costcoSave.disabled).toBe(true);
    expect(costcoSave.classList.contains("btn-secondary")).toBe(true);

    // Reverting Walmart back to its saved value restores quiet secondary disabled state.
    select.value = "Alex";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    expect(select.value).toBe("Alex");
    expect(walmartSave.disabled).toBe(true);
    expect(walmartSave.classList.contains("btn-secondary")).toBe(true);
    expect(walmartRow.classList.contains("owner-row-dirty")).toBe(false);
  });
});
