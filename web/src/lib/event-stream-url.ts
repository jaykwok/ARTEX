// All EventSource streams run on the same origin and authenticate via the
// artex_token session cookie, so JWTs never appear in URLs or access logs.
export function eventStreamURL(path: string): string {
  const url = new URL(path, "http://same-origin.local");
  url.searchParams.delete("token");
  return `${url.pathname}${url.search}`;
}
