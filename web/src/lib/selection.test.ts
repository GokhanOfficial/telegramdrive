import { describe, expect, it } from "vitest";
import { emptySelection, moveFocus, prune, select, toggle } from "./selection";

const order = ["a", "b", "c", "d", "e", "f"];
const plain = { shift: false, toggle: false };
const shift = { shift: true, toggle: false };
const ctrl = { shift: false, toggle: true };
const ids = (s: { selected: ReadonlySet<string> }) => [...s.selected].sort();

describe("selection", () => {
  it("plain click selects only the clicked item", () => {
    let s = select(emptySelection, order, "b", plain);
    s = select(s, order, "d", plain);
    expect(ids(s)).toEqual(["d"]);
  });

  it("shift selects the range from the anchor, in either direction", () => {
    let s = select(emptySelection, order, "b", plain);
    s = select(s, order, "e", shift);
    expect(ids(s)).toEqual(["b", "c", "d", "e"]);
    // A second shift-click re-ranges from the same anchor instead of growing.
    s = select(s, order, "a", shift);
    expect(ids(s)).toEqual(["a", "b"]);
  });

  it("ctrl toggles single items and moves the anchor", () => {
    let s = select(emptySelection, order, "a", plain);
    s = select(s, order, "c", ctrl);
    s = select(s, order, "a", ctrl);
    expect(ids(s)).toEqual(["c"]);
    // The anchor is now c, so shift extends from there.
    s = select(s, order, "e", shift);
    expect(ids(s)).toEqual(["c", "d", "e"]);
  });

  it("ctrl+shift adds a range to the existing selection", () => {
    let s = select(emptySelection, order, "a", plain);
    s = select(s, order, "d", ctrl);
    s = select(s, order, "f", { shift: true, toggle: true });
    expect(ids(s)).toEqual(["a", "d", "e", "f"]);
  });

  it("shift without an anchor selects just the item", () => {
    const s = select(emptySelection, order, "c", shift);
    expect(ids(s)).toEqual(["c"]);
  });

  it("checkbox toggle keeps other selected items", () => {
    let s = select(emptySelection, order, "a", plain);
    s = toggle(s, "b");
    expect(ids(s)).toEqual(["a", "b"]);
  });

  it("shift+arrow extends from the anchor and can shrink back", () => {
    let s = select(emptySelection, order, "c", plain);
    s = moveFocus(s, order, 1, true);
    s = moveFocus(s, order, 1, true);
    expect(ids(s)).toEqual(["c", "d", "e"]);
    s = moveFocus(s, order, -1, true);
    expect(ids(s)).toEqual(["c", "d"]);
    s = moveFocus(s, order, 10, false);
    expect(ids(s)).toEqual(["f"]);
  });

  it("prune drops vanished ids and a vanished anchor", () => {
    let s = select(emptySelection, order, "b", plain);
    s = select(s, order, "d", shift);
    s = prune(s, new Set(["a", "c", "e"]));
    expect(ids(s)).toEqual(["c"]);
    expect(s.anchor).toBeNull();
  });
});
