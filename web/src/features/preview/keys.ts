/**
 * Space and Enter belong to the focused button: without this the player's
 * document-wide hotkeys would also react to them.
 */
export function keepKeys(e: { key: string; stopPropagation: () => void }) {
  if (e.key === "Enter" || e.key === " ") e.stopPropagation();
}
