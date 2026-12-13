import { Bold, Code, Heading2, Italic, Link, List, ListOrdered, Quote } from "lucide-react";
import { forwardRef, useCallback, useImperativeHandle, useLayoutEffect, useRef, type KeyboardEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { CinemaButton } from "./parts";
import { applyFormat, type FormatAction } from "./markdownFormat";

export interface EditorHandle {
  format: (action: FormatAction) => void;
  focus: () => void;
}

const SHORTCUT: Record<string, FormatAction> = { b: "bold", i: "italic", k: "link" };

/** The plain-text surface of the editor; Markdown formatting goes through `handle`. */
export const TextEditor = forwardRef<
  EditorHandle,
  {
    value: string;
    onChange: (value: string) => void;
    label: string;
    wrap: boolean;
    markdown: boolean;
  }
>(function TextEditor({ value, onChange, label, wrap, markdown }, handle) {
  const area = useRef<HTMLTextAreaElement>(null);
  const pending = useRef<[number, number] | null>(null);

  const format = useCallback(
    (action: FormatAction) => {
      const el = area.current;
      if (!el) return;
      const edit = applyFormat(action, el.value, el.selectionStart, el.selectionEnd);
      el.focus({ preventScroll: true });
      if (edit.value === el.value) {
        el.setSelectionRange(edit.start, edit.end);
        return;
      }
      pending.current = [edit.start, edit.end];
      onChange(edit.value);
    },
    [onChange],
  );
  useImperativeHandle(handle, () => ({ format, focus: () => area.current?.focus({ preventScroll: true }) }), [format]);

  // The controlled value is replaced on the next render; only then does the selection stick.
  useLayoutEffect(() => {
    const sel = pending.current;
    const el = area.current;
    if (!sel || !el) return;
    pending.current = null;
    el.focus({ preventScroll: true });
    el.setSelectionRange(sel[0], sel[1]);
  });

  useLayoutEffect(() => {
    area.current?.focus({ preventScroll: true });
  }, []);

  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    const mod = e.ctrlKey || e.metaKey;
    if (!mod || e.altKey) return;
    const key = e.key.toLowerCase();
    // Ctrl/Cmd+S is handled by the whole editor, so it also works from the toolbar.
    if (markdown && !e.shiftKey && SHORTCUT[key]) {
      e.preventDefault();
      format(SHORTCUT[key]!);
    }
  };

  return (
    <textarea
      ref={area}
      className="tgd-editor-text"
      data-wrap={wrap}
      value={value}
      aria-label={label}
      spellCheck={markdown}
      autoCapitalize="off"
      autoCorrect="off"
      onChange={(e) => onChange(e.target.value)}
      onKeyDown={onKeyDown}
    />
  );
});

const ACTIONS: { action: FormatAction; icon: ReactNode }[] = [
  { action: "bold", icon: <Bold /> },
  { action: "italic", icon: <Italic /> },
  { action: "heading", icon: <Heading2 /> },
  { action: "bullet", icon: <List /> },
  { action: "numbered", icon: <ListOrdered /> },
  { action: "code", icon: <Code /> },
  { action: "link", icon: <Link /> },
  { action: "quote", icon: <Quote /> },
];

/** Markdown formatting buttons; the editor takes focus back after each press. */
export function FormatBar({ onFormat, disabled }: { onFormat: (a: FormatAction) => void; disabled?: boolean }) {
  const { t } = useTranslation();
  return (
    <div className="tgd-docbar-group" role="group" aria-label={t("editor.formatting")}>
      {ACTIONS.map(({ action, icon }) => (
        <CinemaButton key={action} label={t(`editor.format.${action}`)} disabled={disabled} onClick={() => onFormat(action)}>
          {icon}
        </CinemaButton>
      ))}
    </div>
  );
}
