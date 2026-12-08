import assert from "node:assert/strict";
import test from "node:test";
import { eventStreamURL } from "../src/lib/event-stream-url.ts";

const origin = "https://console.example";
const path = "/api/events?since=5";

test("same-origin stream URLs never include the session token", () => {
  for (const base of ["", "/backend", origin, origin + "/"]) {
    const url = new URL(eventStreamURL(base, path, origin, "private"), origin);
    assert.equal(url.origin, origin);
    assert.equal(url.search, "?since=5");
    assert.ok(url.pathname.endsWith("/api/events"));
  }
});

test("a configured cross-origin stream retains its cursor and authentication", () => {
  const base = "https://streams.example/prefix/";
  const url = new URL(eventStreamURL(base, path, origin, "a+b"));
  assert.equal(url.pathname, "/prefix/api/events");
  assert.equal(url.searchParams.get("since"), "5");
  assert.equal(url.searchParams.get("token"), "a+b");
  assert.equal(new URL(eventStreamURL(base, path, origin, null)).search, "?since=5");
});
