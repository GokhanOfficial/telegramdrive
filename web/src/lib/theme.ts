import { useSyncExternalStore } from "react";
import { readPref, writePref } from "./storage";

export type ThemePref = "system" | "light" | "dark";
const KEY = "tgd.theme";
const listeners = new Set<() => void>();

function current(): ThemePref {
  try {
    const raw = localStorage.getItem(KEY);
    return raw === "light" || raw === "dark" ? raw : "system";
  } catch {
    return "system";
  }
}

let pref: ThemePref = current();

export function setTheme(next: ThemePref): void {
  pref = next;
  try {
    if (next === "system") localStorage.removeItem(KEY);
    else localStorage.setItem(KEY, next);
  } catch {
    // ignore
  }
  const root = document.documentElement;
  if (next === "system") delete root.dataset.theme;
  else root.dataset.theme = next;
  listeners.forEach((l) => l());
}

export function useTheme(): ThemePref {
  return useSyncExternalStore(
    (fn) => {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    () => pref,
  );
}

// Re-export for modules that only need generic prefs.
export { readPref, writePref };
