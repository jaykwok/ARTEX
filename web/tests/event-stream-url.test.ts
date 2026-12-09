import assert from "node:assert/strict";
import test from "node:test";
import { eventStreamURL } from "../src/lib/event-stream-url.ts";

test("eventStreamURL always stays same-origin and preserves stream cursors", () => {
  assert.equal(eventStreamURL("/api/events?since=5"), "/api/events?since=5");
  assert.equal(
    eventStreamURL("/api/exploration/activity/stream?task=7&since=42"),
    "/api/exploration/activity/stream?task=7&since=42",
  );
});

test("eventStreamURL strips any token query parameter so JWTs never leak into URLs", () => {
  assert.equal(eventStreamURL("/api/events?since=5&token=secret-jwt"), "/api/events?since=5");
  assert.equal(eventStreamURL("/api/logs/stream?token=secret-jwt"), "/api/logs/stream");
});
