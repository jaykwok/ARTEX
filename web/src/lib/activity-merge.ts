import type { Activity } from "./types";

export interface LiveDeltaState {
  kind: "text" | "thinking";
  text: string;
  worker?: string;
}

export interface LiveDeltaFrame {
  kind?: string;
  delta?: string;
  worker?: string;
}

// History and live responses can overlap or arrive out of order. A persisted
// activity's seq is its identity; replay must not duplicate rows or token totals.
export function mergeActivities(current: Activity[], incoming: Activity[]): Activity[] {
  if (!incoming.length) return current;
  const bySeq = new Map<number, Activity>();
  for (const activity of current) bySeq.set(activity.seq, activity);
  for (const activity of incoming) bySeq.set(activity.seq, activity);
  return [...bySeq.values()].sort((left, right) => left.seq - right.seq);
}

// Accumulates transient token-level SSE delta frames into the live streaming bubble.
export function reduceLiveDelta(
  current: LiveDeltaState | null | undefined,
  frame: LiveDeltaFrame,
): LiveDeltaState | null {
  if ((frame.kind !== "text" && frame.kind !== "thinking") || !frame.delta) {
    return current ?? null;
  }
  const kind = frame.kind;
  if (current && current.kind === kind) {
    return { kind, text: current.text + frame.delta, worker: frame.worker ?? current.worker };
  }
  return { kind, text: frame.delta, worker: frame.worker };
}
