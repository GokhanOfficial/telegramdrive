import { nodes } from "@/api/endpoints";
import type { Id, NodeKind } from "@/api/types";
import type { ConflictDecision, ConflictItem } from "./ConflictDialog";

type Asker = (items: ConflictItem[]) => Promise<Map<string, ConflictDecision> | null>;

let asker: Asker | null = null;

/** Called by ConflictHost; there is at most one mounted host. */
export function registerConflictAsker(a: Asker | null): void {
  asker = a;
}

/**
 * Looks up which incoming names already exist in `parent` and asks the user
 * what to do about each. Resolves with a decision per conflicting name (empty
 * when nothing conflicts), or null when the user cancels. A failed lookup is
 * not a blocker: the operation proceeds with the server's default policy.
 */
export async function resolveConflicts(parent: Id, incoming: { name: string; kind: NodeKind }[]): Promise<Map<string, ConflictDecision> | null> {
  const kinds = new Map<string, NodeKind>();
  for (const i of incoming) if (!kinds.has(i.name)) kinds.set(i.name, i.kind);
  if (kinds.size === 0 || !asker) return new Map();
  const allNames = [...kinds.keys()];
  const found = [];
  try {
    for (let i = 0; i < allNames.length; i += 500) {
      const res = await nodes.checkConflicts(parent, allNames.slice(i, i + 500));
      if (res.conflicts) found.push(...res.conflicts);
    }
  } catch {
    return new Map();
  }
  if (found.length === 0) return new Map();
  return asker(found.map((c) => ({ name: c.name, existing: c, incoming: kinds.get(c.name) ?? "file" })));
}
