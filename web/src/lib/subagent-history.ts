import type { Activity } from "./types";

export type SubagentHistory = {
  id: string;
  role: string;
  workflowStep?: string;
  steps: Activity[];
};

// Only fold rows whose parent is unambiguous in the loaded history. A page can
// start midway through a call, and inherited tasks can reuse provider call IDs.
export function partitionSubagentHistory(activity: Activity[]) {
  const parentKey = (row: Activity, call: string) =>
    JSON.stringify([row.source_task_id, !!row.inherited, row.intent_id, row.main_seg ?? 0, call]);
  const parents = new Map<string, Activity | null>();
  for (const row of activity) {
    if (row.kind !== "tool_use" || !row.tool_use_id || row.metadata?.subagent ||
        (row.tool !== "Agent" && row.tool !== "RunWorkflow")) continue;
    const key = parentKey(row, row.tool_use_id);
    parents.set(key, parents.has(key) ? null : row);
  }
  const children = new Map<Activity, Map<string, SubagentHistory>>();
  const top: Activity[] = [];
  for (const row of activity) {
    const tag = row.metadata?.subagent;
    const parent = typeof tag?.parent_tool_use_id === "string" && parents.get(parentKey(row, tag.parent_tool_use_id));
    if (!parent || !tag || typeof tag.id !== "string" || !tag.id || typeof tag.role !== "string" || !tag.role ||
        row.kind === "intercept_request") {
      top.push(row);
      continue;
    }
    if (row.kind === "usage") continue;
    let runs = children.get(parent);
    if (!runs) {
      runs = new Map();
      children.set(parent, runs);
    }
    let run = runs.get(tag.id);
    if (!run) {
      run = { id: tag.id, role: tag.role, workflowStep: typeof tag.workflow_step === "string" ? tag.workflow_step : undefined, steps: [] };
      runs.set(tag.id, run);
    }
    run.steps.push(row);
  }
  return { top, children };
}
