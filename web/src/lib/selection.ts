// Explorer selection model: a pure reducer over an ordered list of ids, so the
// Shift/Ctrl semantics are testable without rendering anything.

export interface Selection {
  selected: ReadonlySet<string>;
  /** Fixed end of a Shift range; the item last clicked without Shift. */
  anchor: string | null;
  /** Item with keyboard focus. */
  focus: string | null;
}

export const emptySelection: Selection = { selected: new Set(), anchor: null, focus: null };

export interface ClickMods {
  shift: boolean;
  /** Ctrl on Windows/Linux, Cmd on macOS. */
  toggle: boolean;
}

function rangeIds(order: readonly string[], a: string, b: string): string[] {
  const i = order.indexOf(a);
  const j = order.indexOf(b);
  if (i < 0 || j < 0) return [b];
  const [lo, hi] = i < j ? [i, j] : [j, i];
  return order.slice(lo, hi + 1);
}

/** Applies a click (or Space/arrow press) on `id` to the selection. */
export function select(sel: Selection, order: readonly string[], id: string, mods: ClickMods): Selection {
  if (mods.shift) {
    const anchor = sel.anchor && order.includes(sel.anchor) ? sel.anchor : id;
    const range = rangeIds(order, anchor, id);
    // Ctrl+Shift adds the range to the existing selection; plain Shift replaces it.
    const next = mods.toggle ? new Set(sel.selected) : new Set<string>();
    for (const r of range) next.add(r);
    return { selected: next, anchor, focus: id };
  }
  if (mods.toggle) {
    const next = new Set(sel.selected);
    if (next.has(id)) {
      // Deselecting keeps the previous anchor while it is still selected.
      next.delete(id);
      const anchor = sel.anchor && next.has(sel.anchor) ? sel.anchor : null;
      return { selected: next, anchor, focus: id };
    }
    next.add(id);
    return { selected: next, anchor: id, focus: id };
  }
  return { selected: new Set([id]), anchor: id, focus: id };
}

/** Checkbox semantics: toggle one item, keep the rest. */
export function toggle(sel: Selection, id: string): Selection {
  return select(sel, [], id, { shift: false, toggle: true });
}

export function selectAll(order: readonly string[]): Selection {
  return { selected: new Set(order), anchor: order[0] ?? null, focus: order[0] ?? null };
}

/** Moves focus by `delta` rows; with `extend` the range from the anchor follows. */
export function moveFocus(sel: Selection, order: readonly string[], delta: number, extend: boolean): Selection {
  if (order.length === 0) return sel;
  const cur = sel.focus ? order.indexOf(sel.focus) : -1;
  const idx = cur < 0 ? (delta > 0 ? 0 : order.length - 1) : Math.max(0, Math.min(order.length - 1, cur + delta));
  const id = order[idx]!;
  return select(sel, order, id, { shift: extend, toggle: false });
}

/** Drops ids that are no longer listed (after a delete, move or refetch). */
export function prune(sel: Selection, present: ReadonlySet<string>): Selection {
  let changed = false;
  const next = new Set<string>();
  for (const id of sel.selected) {
    if (present.has(id)) next.add(id);
    else changed = true;
  }
  const anchor = sel.anchor && present.has(sel.anchor) ? sel.anchor : null;
  const focus = sel.focus && present.has(sel.focus) ? sel.focus : null;
  if (!changed && anchor === sel.anchor && focus === sel.focus) return sel;
  return { selected: next, anchor, focus };
}
