import * as React from "react";

import { getLocalStorageValue, setLocalStorageValue } from "@/lib/local-storage.client";

export type SortDirection = "asc" | "desc";

export interface SortPreference<Field extends string> {
  field: Field;
  direction: SortDirection;
}

function readStoredSortPreference<Field extends string>(
  key: string,
  fields: readonly Field[],
  defaultField: Field,
  defaultDirection: SortDirection,
): SortPreference<Field> {
  const raw = getLocalStorageValue(key);
  if (raw) {
    try {
      const parsed = JSON.parse(raw) as Partial<SortPreference<string>>;
      const field = fields.find((candidate) => candidate === parsed.field);
      const direction = parsed.direction === "asc" || parsed.direction === "desc" ? parsed.direction : null;
      if (field && direction) return { field, direction };
    } catch {
      // Ignore malformed or legacy preferences and retain the current default.
    }
  }
  return { field: defaultField, direction: defaultDirection };
}

export function useStoredSortPreference<Field extends string>(
  key: string,
  fields: readonly Field[],
  defaultField: Field,
  defaultDirection: SortDirection,
) {
  const [preference, setPreference] = React.useState<SortPreference<Field>>(() =>
    readStoredSortPreference(key, fields, defaultField, defaultDirection),
  );

  React.useEffect(() => {
    setLocalStorageValue(key, JSON.stringify(preference));
  }, [key, preference]);

  return [preference, setPreference] as const;
}
