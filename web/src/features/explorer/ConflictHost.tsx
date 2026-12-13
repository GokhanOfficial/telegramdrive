import { useEffect, useRef, useState } from "react";
import { ConflictDialog, type ConflictDecision, type ConflictItem } from "./ConflictDialog";
import { registerConflictAsker } from "./conflictPrompt";

interface Pending {
  id: number;
  items: ConflictItem[];
  resolve: (d: Map<string, ConflictDecision> | null) => void;
}

/** Mounted once near the app root; shows queued conflict prompts one at a time. */
export function ConflictHost() {
  const [queue, setQueue] = useState<Pending[]>([]);
  const nextId = useRef(1);
  const queueRef = useRef(queue);
  queueRef.current = queue;
  useEffect(() => {
    registerConflictAsker((items) => new Promise((resolve) => setQueue((q) => [...q, { id: nextId.current++, items, resolve }])));
    return () => {
      registerConflictAsker(null);
      for (const p of queueRef.current) p.resolve(null);
    };
  }, []);
  const head = queue[0];
  if (!head) return null;
  const done = (d: Map<string, ConflictDecision> | null) => {
    head.resolve(d);
    setQueue((q) => q.slice(1));
  };
  return <ConflictDialog key={head.id} items={head.items} onResolve={done} onCancel={() => done(null)} />;
}
