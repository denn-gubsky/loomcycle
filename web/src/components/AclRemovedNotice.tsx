import { useMemo } from "react";
import type { TranscriptEvent } from "../api";
import { aclRemovedTools } from "../lib/aclAccess";
import { useRunsT } from "../i18n/runs";

// AclRemovedNotice tells the operator which tools the caller's access-control
// rules withheld from this run (the run-start capability_inert events with gate
// "acl"). Informational, not an error: the run proceeds without them, and the
// model never sees them in its tool schema.
export default function AclRemovedNotice({ events }: { events: TranscriptEvent[] }) {
  const t = useRunsT();
  const removed = useMemo(() => aclRemovedTools(events), [events]);
  if (removed.length === 0) return null;
  const tools = removed.map((tool, i) => (
    <span key={tool}>
      {i > 0 && ", "}
      <code>{tool}</code>
    </span>
  ));
  return (
    <div className="live-run-acl-notice" role="note">
      {t.rich("runs.acl.removed", { count: removed.length, tools: <>{tools}</> })}
    </div>
  );
}
