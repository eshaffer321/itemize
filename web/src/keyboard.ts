export function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
    return true;
  }
  return target.isContentEditable || target.closest('[contenteditable="true"]') !== null;
}

export function installSearchShortcut(): () => void {
  function handleKeyDown(e: KeyboardEvent) {
    if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) {
      return;
    }
    if (isEditableTarget(e.target)) {
      return;
    }
    const target = document.querySelector<HTMLElement>("[data-shortcut-search]");
    if (!target) {
      return;
    }
    e.preventDefault();
    target.focus();
    if (target instanceof HTMLInputElement) {
      target.select();
    }
  }

  window.addEventListener("keydown", handleKeyDown);
  return () => {
    window.removeEventListener("keydown", handleKeyDown);
  };
}

export function onEscapeKey(handler: () => boolean): () => void {
  function handleKeyDown(e: KeyboardEvent) {
    if (e.key !== "Escape" || e.defaultPrevented) {
      return;
    }
    if (handler()) {
      e.preventDefault();
    }
  }

  window.addEventListener("keydown", handleKeyDown);
  return () => {
    window.removeEventListener("keydown", handleKeyDown);
  };
}
