import * as React from "react";

// Runs fn on a fixed interval only while the browser tab is visible, and triggers
// one immediate refresh when returning from a hidden tab. Pass delayMs = null or
// { enabled: false } to pause/disable polling (e.g. for terminal tasks or idle panels).
export function useVisibleInterval(
  fn: () => void,
  delayMs: number | null,
  options?: { enabled?: boolean },
) {
  const fnRef = React.useRef(fn);
  fnRef.current = fn;
  const enabled = options?.enabled ?? true;

  React.useEffect(() => {
    if (!enabled || delayMs === null || delayMs <= 0) return;

    const tick = () => {
      if (typeof document !== "undefined" && document.visibilityState === "hidden") {
        return;
      }
      fnRef.current();
    };

    const onVisibility = () => {
      if (document.visibilityState === "visible") {
        fnRef.current();
      }
    };

    const timer = setInterval(tick, delayMs);
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVisibility);
    }
    return () => {
      clearInterval(timer);
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onVisibility);
      }
    };
  }, [delayMs, enabled]);
}
