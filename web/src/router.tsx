import type { JSX } from "@solidjs/web";
import { createSignal } from "solid-js";

function normalizePathname(path: string): string {
  if (path.length > 1) {
    return path.replace(/\/+$/, "") || "/";
  }
  return path || "/";
}

function readLocationPathname(): string {
  return normalizePathname(window.location.pathname);
}

function readLocationSearch(): string {
  return window.location.search;
}

const [currentPathname, setCurrentPathname] = createSignal(readLocationPathname());
const [currentSearch, setCurrentSearch] = createSignal(readLocationSearch());

window.addEventListener("popstate", () => {
  setCurrentPathname(readLocationPathname());
  setCurrentSearch(readLocationSearch());
});

export function pathname(): string {
  return currentPathname();
}

export function locationSearch(): string {
  return currentSearch();
}

export function navigate(path: string, opts?: { replace?: boolean }): void {
  const url = new URL(path, window.location.origin);
  if (url.origin !== window.location.origin) {
    return;
  }
  const next = url.pathname + url.search + url.hash;
  const current = window.location.pathname + window.location.search + window.location.hash;
  if (opts?.replace) {
    window.history.replaceState(null, "", next);
  } else if (next !== current) {
    window.history.pushState(null, "", next);
  }
  setCurrentPathname(normalizePathname(url.pathname));
  setCurrentSearch(url.search);
}

export function matchRoute(pattern: string, path: string): Record<string, string> | null {
  const patNorm = normalizePathname(pattern);
  const pathNorm = normalizePathname(path);
  const patSegs = patNorm === "/" ? [] : patNorm.slice(1).split("/");
  const pathSegs = pathNorm === "/" ? [] : pathNorm.slice(1).split("/");
  if (patSegs.length !== pathSegs.length) {
    return null;
  }
  const params: Record<string, string> = {};
  for (let i = 0; i < patSegs.length; i++) {
    const patSeg = patSegs[i];
    const pathSeg = pathSegs[i];
    if (patSeg === undefined || pathSeg === undefined) {
      return null;
    }
    if (patSeg.startsWith(":") && patSeg.length > 1) {
      try {
        params[patSeg.slice(1)] = decodeURIComponent(pathSeg);
      } catch {
        return null;
      }
      continue;
    }
    if (patSeg !== pathSeg) {
      return null;
    }
  }
  return params;
}

export interface LinkProps {
  href: string;
  class?: JSX.AnchorHTMLAttributes<HTMLAnchorElement>["class"];
  "aria-current"?: JSX.AnchorHTMLAttributes<HTMLAnchorElement>["aria-current"];
  replace?: boolean;
  children?: JSX.Element;
}

export function Link(props: LinkProps) {
  function handleClick(e: MouseEvent) {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) {
      return;
    }
    const url = new URL(props.href, window.location.origin);
    if (url.origin !== window.location.origin) {
      return;
    }
    e.preventDefault();
    navigate(url.pathname + url.search + url.hash, { replace: props.replace });
  }

  return (
    <a
      href={props.href}
      class={props.class}
      aria-current={props["aria-current"]}
      onClick={handleClick}
    >
      {props.children}
    </a>
  );
}
