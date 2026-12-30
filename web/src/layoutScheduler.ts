/**
 * Shared read-then-write requestAnimationFrame layout scheduler.
 *
 * Coalesces layout reads (scrollWidth, clientWidth, scrollLeft, scrollHeight,
 * clientHeight) across all mounted ScrollRegion instances and the App shell
 * into a single animation frame, executing EVERY DOM measurement before ANY
 * reactive signal write or class mutation to eliminate forced reflows.
 */

export type LayoutCommit = () => void;
export type LayoutTask = () => LayoutCommit | undefined;

const pendingTasks = new Set<LayoutTask>();
let scheduledRafId: number | undefined;
let scheduledRafOwner: typeof globalThis.requestAnimationFrame | undefined;

function runBatch(): void {
  scheduledRafId = undefined;
  scheduledRafOwner = undefined;
  if (pendingTasks.size === 0) {
    return;
  }

  const batch = Array.from(pendingTasks);
  pendingTasks.clear();

  // Phase 1: perform all layout reads with zero intervening DOM writes.
  const commits: LayoutCommit[] = [];
  for (const task of batch) {
    const commit = task();
    if (commit) {
      commits.push(commit);
    }
  }

  // Phase 2: apply all state/class mutations after every measurement completes.
  for (const commit of commits) {
    commit();
  }
}

export function scheduleLayoutTask(task: LayoutTask): void {
  if (typeof requestAnimationFrame !== "function") {
    const commit = task();
    commit?.();
    return;
  }

  pendingTasks.add(task);
  if (scheduledRafId !== undefined && scheduledRafOwner === requestAnimationFrame) {
    return;
  }

  scheduledRafOwner = requestAnimationFrame;
  scheduledRafId = requestAnimationFrame(runBatch);
}

export function cancelLayoutTask(task: LayoutTask): void {
  pendingTasks.delete(task);
  if (pendingTasks.size === 0 && scheduledRafId !== undefined) {
    const id = scheduledRafId;
    scheduledRafId = undefined;
    scheduledRafOwner = undefined;
    if (typeof cancelAnimationFrame === "function") {
      cancelAnimationFrame(id);
    }
  }
}
