import assert from "node:assert/strict";
import test from "node:test";
import type { Activity } from "../src/lib/types.ts";
import { partitionSubagentHistory } from "../src/lib/subagent-history.ts";

const parent: Activity = { seq: 1, worker: "mainagent", ts: "", kind: "tool_use", summary: "", tool: "RunWorkflow", tool_use_id: "call" };
function child(seq: number, id: string): Activity {
  return { ...parent, seq, kind: "text", metadata: { subagent: { parent_tool_use_id: "call", id, role: "review" } } };
}

test("interleaved child histories remain separate and approvals stay visible", () => {
  const a = child(2, "a"), b = child(3, "b"), c = child(4, "a");
  const approval: Activity = { ...child(5, "a"), kind: "intercept_request" };
  const usage: Activity = { ...child(6, "a"), kind: "usage" };
  const { top, children } = partitionSubagentHistory([parent, a, b, c, approval, usage]);
  assert.deepEqual(top, [parent, approval]);
  assert.deepEqual(children.get(parent)?.get("a")?.steps, [a, c]);
  assert.deepEqual(children.get(parent)?.get("b")?.steps, [b]);
});

test("missing, ambiguous and unrelated parent calls leave records visible", () => {
  const row = child(4, "a");
  for (const prefix of [[], [parent, { ...parent, seq: 2 }], [{ ...parent, tool: "Read" }],
    [{ ...parent, source_task_id: "other", inherited: true }]]) {
    assert.deepEqual(partitionSubagentHistory([...prefix, row]).top, [...prefix, row]);
  }
});
