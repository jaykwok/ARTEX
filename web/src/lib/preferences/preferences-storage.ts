import { setClientCookie } from "../cookie.client";
import { setLocalStorageValue } from "../local-storage.client";
import { PREFERENCE_PERSISTENCE, type PreferenceKey } from "./preferences-config";

export async function persistPreference(key: PreferenceKey, value: string) {
  switch (PREFERENCE_PERSISTENCE[key]) {
    case "client-cookie":
      setClientCookie(key, value);
      return;
    case "localStorage":
      setLocalStorageValue(key, value);
      return;
    default:
      return;
  }
}
