import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import {
  Link,
  locationSearch,
  matchRoute,
  navigate,
  pathname,
  prefetchPath,
  registerRoutePrefetcher,
} from "./router";

let dispose: (() => void) | undefined;

function mountLink(props: { href: string; replace?: boolean; class?: string }): HTMLAnchorElement {
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(
    () => (
      <Link href={props.href} replace={props.replace} class={props.class}>
        Go
      </Link>
    ),
    container,
  );
  flush();
  const anchor = container.querySelector("a");
  if (!anchor) {
    throw new Error("missing anchor element");
  }
  return anchor;
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  registerRoutePrefetcher(null);
  navigate("/", { replace: true });
  flush();
});

describe("matchRoute", () => {
  it("matches exact routes and normalizes trailing slashes", () => {
    expect(matchRoute("/", "/")).toEqual({});
    expect(matchRoute("/orders", "/orders")).toEqual({});
    expect(matchRoute("/orders", "/orders/")).toEqual({});
    expect(matchRoute("/orders/", "/orders")).toEqual({});
    expect(matchRoute("/orders/:id", "/orders/123/")).toEqual({ id: "123" });
  });

  it("decodes percent-encoded route params and rejects malformed encodings", () => {
    expect(matchRoute("/orders/:id", "/orders/homedepot-refund%3AWN123456")).toEqual({
      id: "homedepot-refund:WN123456",
    });
    expect(matchRoute("/orders/:id", "/orders/foo%2Fbar")).toEqual({ id: "foo/bar" });
    expect(matchRoute("/orders/:id", "/orders/%ZZ")).toBeNull();
  });

  it("returns null on segment count or static segment mismatches", () => {
    expect(matchRoute("/orders/:id", "/orders")).toBeNull();
    expect(matchRoute("/orders/:id", "/orders/123/extra")).toBeNull();
    expect(matchRoute("/orders/:id", "/items/123")).toBeNull();
    expect(matchRoute("/", "/health")).toBeNull();
  });
});

describe("navigate and popstate", () => {
  it("updates history and pathname signal on navigate, replace, and popstate", () => {
    const startLength = window.history.length;

    navigate("/orders/42?tab=items");
    flush();
    expect(pathname()).toBe("/orders/42");
    expect(locationSearch()).toBe("?tab=items");
    expect(window.location.pathname).toBe("/orders/42");
    expect(window.location.search).toBe("?tab=items");
    expect(window.history.length).toBe(startLength + 1);

    const lenAfterPush = window.history.length;
    navigate("/orders/99", { replace: true });
    flush();
    expect(pathname()).toBe("/orders/99");
    expect(locationSearch()).toBe("");
    expect(window.location.pathname).toBe("/orders/99");
    expect(window.history.length).toBe(lenAfterPush);

    window.history.pushState(null, "", "/sync?run_id=7");
    window.dispatchEvent(new PopStateEvent("popstate"));
    flush();
    expect(pathname()).toBe("/sync");
    expect(locationSearch()).toBe("?run_id=7");
  });

  it("ignores cross-origin and protocol-relative navigation targets", () => {
    navigate("/orders");
    flush();
    navigate("https://evil.example/steal");
    navigate("//evil.example/steal");
    flush();
    expect(pathname()).toBe("/orders");
    expect(window.location.pathname).toBe("/orders");
  });
});

describe("Link", () => {
  it("intercepts unmodified left clicks and supports replace", () => {
    const anchor = mountLink({ href: "/orders/1", class: "nav-link" });
    expect(anchor.className).toBe("nav-link");

    const ev = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
    anchor.dispatchEvent(ev);
    flush();

    expect(ev.defaultPrevented).toBe(true);
    expect(pathname()).toBe("/orders/1");
    expect(window.location.pathname).toBe("/orders/1");

    dispose?.();
    dispose = undefined;
    document.body.replaceChildren();
    const lenBeforeReplace = window.history.length;

    const replaceAnchor = mountLink({ href: "/orders/2", replace: true });
    const replaceEv = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
    replaceAnchor.dispatchEvent(replaceEv);
    flush();

    expect(replaceEv.defaultPrevented).toBe(true);
    expect(pathname()).toBe("/orders/2");
    expect(window.history.length).toBe(lenBeforeReplace);
  });

  it("passes through modified clicks, non-left clicks, and cross-origin links", () => {
    const anchor = mountLink({ href: "/orders/1" });
    const bypassEvents = [
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, metaKey: true }),
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ctrlKey: true }),
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, shiftKey: true }),
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, altKey: true }),
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 1 }),
    ];

    for (const ev of bypassEvents) {
      ev.preventDefault = () => {
        throw new Error("should not intercept modified or non-left click");
      };
      anchor.dispatchEvent(ev);
    }
    expect(pathname()).toBe("/");

    dispose?.();
    dispose = undefined;
    document.body.replaceChildren();

    const externalAnchor = mountLink({ href: "https://example.com/outside" });
    const extEv = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
    extEv.preventDefault = () => {
      throw new Error("should not intercept cross-origin link");
    };
    externalAnchor.dispatchEvent(extEv);
    expect(pathname()).toBe("/");
  });

  it("triggers registered route prefetcher on pointerdown, pointerenter, and focus for same-origin links only", () => {
    const prefetched: string[] = [];
    registerRoutePrefetcher((path) => {
      prefetched.push(path);
    });

    const anchor = mountLink({ href: "/orders/WMT-42/?tab=items#splits" });
    anchor.dispatchEvent(new Event("pointerdown", { bubbles: true }));
    anchor.dispatchEvent(new Event("pointerenter", { bubbles: true }));
    anchor.dispatchEvent(new FocusEvent("focus", { bubbles: true }));
    expect(prefetched).toEqual(["/orders/WMT-42", "/orders/WMT-42", "/orders/WMT-42"]);

    dispose?.();
    dispose = undefined;
    document.body.replaceChildren();

    const external = mountLink({ href: "https://evil.example/orders" });
    external.dispatchEvent(new Event("pointerdown", { bubbles: true }));
    external.dispatchEvent(new Event("pointerenter", { bubbles: true }));
    external.dispatchEvent(new FocusEvent("focus", { bubbles: true }));
    prefetchPath("//evil.example/orders");
    expect(prefetched).toEqual(["/orders/WMT-42", "/orders/WMT-42", "/orders/WMT-42"]);
  });
});
