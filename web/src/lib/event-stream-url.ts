// Same-origin EventSource requests already include the ARTEX session cookie.
export function eventStreamURL(base: string, path: string, pageOrigin: string, token: string | null): string {
  const url = base.replace(/\/$/, "") + path;
  if (!base || !token || !pageOrigin) return url;
  const target = new URL(url, pageOrigin);
  if (target.origin === pageOrigin) return url;
  target.searchParams.set("token", token);
  return target.href;
}
