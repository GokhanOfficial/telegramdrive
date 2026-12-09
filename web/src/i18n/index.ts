import i18n from "i18next";
import { initReactI18next } from "react-i18next";
import { en } from "./en";
import { tr } from "./tr";
import type { Locale } from "@/api/types";

export const LOCALES: Locale[] = ["en", "tr"];
const KEY = "tgd.locale";

export function isLocale(v: unknown): v is Locale {
  return v === "en" || v === "tr";
}

function initialLocale(): Locale {
  try {
    const saved = localStorage.getItem(KEY);
    if (isLocale(saved)) return saved;
  } catch {
    // ignore
  }
  const nav = typeof navigator !== "undefined" ? navigator.language.toLowerCase() : "en";
  return nav.startsWith("tr") ? "tr" : "en";
}

void i18n.use(initReactI18next).init({
  resources: { en: { translation: en }, tr: { translation: tr } },
  lng: initialLocale(),
  fallbackLng: "en",
  interpolation: { escapeValue: false },
  returnNull: false,
});

/** Switches the UI language and remembers it on this device. */
export function applyLocale(locale: Locale): void {
  try {
    localStorage.setItem(KEY, locale);
  } catch {
    // ignore
  }
  document.documentElement.lang = locale;
  void i18n.changeLanguage(locale);
}

document.documentElement.lang = i18n.language;

export default i18n;
