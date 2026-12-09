import { useSearchParams } from "react-router-dom";

/** Keep tabs shareable and restore them on refresh and browser back/forward. */
export function useQueryTab(values: readonly string[], fallback: string) {
  const [params, setParams] = useSearchParams();
  const requested = params.get("tab") ?? fallback;
  const tab = values.includes(requested) ? requested : fallback;
  const setTab = (next: string) => {
    if (!values.includes(next) || next === tab) return;
    const nextParams = new URLSearchParams(params);
    if (next === fallback) nextParams.delete("tab");
    else nextParams.set("tab", next);
    setParams(nextParams);
  };
  return [tab, setTab] as const;
}
