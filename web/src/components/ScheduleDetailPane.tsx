import { useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import {
  getScheduleState,
  schedulePause,
  scheduleResume,
  scheduleRunNow,
  ScheduleDefRow,
  scheduleDefGet,
  scheduleDefList,
  scheduleDefRetire,
  scheduleDefActivate,
  ScheduleListEntry,
  ScheduleStateView,
} from "../api";
import { SourceChip } from "../pages/SchedulesView";
import { pausedText, relativeTime, stateMark } from "../pages/schedules/rows";
import { DetailHeader, MetaGrid } from "./console/parts";
import ScheduleHookList from "./ScheduleHookList";
import CaptureDisabledBadge from "./CaptureDisabledBadge";

interface Props {
  entry: ScheduleListEntry;
  onMutated: () => void;
  onForkTemplate: () => void;
}

// ScheduleDetailPane is the Schedules console's right pane: one header line
// (where the schedule sits, its name, then its actions — run now, pause or
// resume, fork, retire), then what it is set to do, what it last did, who it
// runs as, its on_complete hooks and its versions.
//
// Polls /state every 5s while mounted so operators see live next/last
// updates without manual refresh.
export default function ScheduleDetailPane({ entry, onMutated, onForkTemplate }: Props) {
  const [substrateRow, setSubstrateRow] = useState<ScheduleDefRow | null>(null);
  const [substrateVersions, setSubstrateVersions] = useState<ScheduleDefRow[]>([]);
  const [state, setState] = useState<ScheduleStateView | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  // Re-fetch substrate detail when the selected entry changes. The
  // list endpoint deliberately omits sensitive fields (credentials),
  // so the detail pane fetches the full row via POST /v1/_scheduledef
  // {op:"get"}. For static-only entries this fetch is skipped — the
  // static_definition is already in the list payload.
  useEffect(() => {
    let cancelled = false;
    setErr(null);
    setSubstrateRow(null);
    setState(null);

    if (entry.in_substrate && entry.active_def_id) {
      scheduleDefGet(entry.active_def_id)
        .then((row) => {
          if (!cancelled) setSubstrateRow(row);
        })
        .catch((e) => {
          if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
        });
      scheduleDefList(entry.name)
        .then((resp) => {
          if (!cancelled) setSubstrateVersions(resp.versions ?? []);
        })
        .catch(() => {
          /* lineage is best-effort */
        });
    }
  }, [entry.name, entry.active_def_id, entry.in_substrate]);

  // Poll runtime state if there's an active substrate def_id.
  //
  // Race fix (v1.x review #2): two slow fetches can race within a
  // single effect lifecycle — tick N starts → tick N+1 starts and
  // finishes first with newer state → tick N finally resolves and
  // overwrites with stale data. The `cancelled` flag only protects
  // the unmount/dep-change case, not in-flight ordering. A
  // monotonically-increasing generation counter solves it: each
  // fetch captures its gen at issue-time and only commits state if
  // its gen is the latest. Effectively cheap (one ref bump per
  // fetch) and self-resetting on dep change because the ref persists
  // but newer fetches monotonically advance.
  const stateGen = useRef(0);
  useEffect(() => {
    if (!entry.active_def_id) return;
    let cancelled = false;
    const fetchState = async () => {
      const gen = ++stateGen.current;
      try {
        const s = await getScheduleState(entry.active_def_id!);
        if (cancelled || gen !== stateGen.current) return;
        setState(s);
      } catch (e) {
        if (cancelled || gen !== stateGen.current) return;
        // 404 is expected when state hasn't been seeded yet; ignore.
        if (!(e instanceof Error && e.message.includes("404"))) {
          setErr(e instanceof Error ? e.message : String(e));
        }
      }
    };
    fetchState();
    const t = setInterval(fetchState, 5000);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [entry.active_def_id]);

  const runMutation = useCallback(
    async (label: string, fn: () => Promise<unknown>) => {
      setBusy(true);
      setErr(null);
      try {
        await fn();
        onMutated();
      } catch (e) {
        setErr(`${label}: ${e instanceof Error ? e.message : String(e)}`);
      } finally {
        setBusy(false);
      }
    },
    [onMutated],
  );

  const handleRunNow = () =>
    runMutation("run-now", () => scheduleRunNow(entry.active_def_id!));
  const handlePause = () =>
    runMutation("pause", () => schedulePause(entry.active_def_id!));
  const handleResume = () =>
    runMutation("resume", () => scheduleResume(entry.active_def_id!));
  const handleRetire = () =>
    runMutation("retire", () => scheduleDefRetire(entry.active_def_id!, true));
  const handleUnretire = () =>
    runMutation("un-retire", () => scheduleDefRetire(entry.active_def_id!, false));
  // Re-activate an older version. ScheduleDef has no standalone promote
  // op, so this forks from the chosen version (auto-promote) — the new
  // version inherits its definition and becomes active.
  const handleActivate = (defID: string) =>
    runMutation("activate", () => scheduleDefActivate(entry.name, defID));

  // Static-yaml side renderer: parse static_definition for the
  // identity/schedule/hooks blocks.
  const staticDef = entry.static_definition as Record<string, unknown> | undefined;
  // Substrate side: prefer the full row (has credentials_keys, user_id, etc.).
  const def = (substrateRow?.definition as Record<string, unknown> | undefined) ?? staticDef;

  const isPaused = Boolean(state?.paused_until && new Date(state.paused_until).getTime() > Date.now());
  const mark = stateMark(state ?? undefined, Date.now());

  const timeValue = (iso?: string) => {
    if (!iso || iso.startsWith("0001-")) return null;
    const rel = relativeTime(iso, Date.now());
    return (
      <>
        <time dateTime={iso}>{iso}</time>
        {rel && <span className="sched-soft"> · {rel}</span>}
      </>
    );
  };
  const held = Boolean(entry.active_def_id);
  const retired = Boolean(substrateRow?.retired);
  const credKeys = def?.user_credentials ? Object.keys(def.user_credentials as Record<string, string>) : [];

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[
          { label: entry.in_substrate ? "schedules" : "yaml templates" },
          { label: entry.name },
        ]}
        actions={
          <>
            {held && (
              <button
                type="button"
                className="console-primary"
                onClick={handleRunNow}
                disabled={busy || retired}
                title="Sets next_run_at to the past so the sweeper fires this def on its next tick; the regular cadence carries on after it. While a run is still going, concurrency_policy decides: forbid skips it, allow starts another, replace cancels the running one."
              >
                Run now
              </button>
            )}
            {held &&
              (isPaused ? (
                <button type="button" onClick={handleResume} disabled={busy}>
                  Resume
                </button>
              ) : (
                <button type="button" onClick={handlePause} disabled={busy || retired}>
                  Pause
                </button>
              ))}
            {entry.in_static && (
              <button type="button" onClick={onForkTemplate} title="Fork this yaml template into a schedule the runtime holds">
                Fork template
              </button>
            )}
            {held &&
              (retired ? (
                <button type="button" onClick={handleUnretire} disabled={busy}>
                  Un-retire
                </button>
              ) : (
                <button type="button" className="danger" onClick={handleRetire} disabled={busy} title="Stop this schedule; un-retire brings it back">
                  Retire
                </button>
              ))}
          </>
        }
      />
      <div className="console-detail-body">
        <div className="sched-summary">
          <SourceChip source={entry.source} />
          {entry.latest_version ? <span className="console-mark">v{entry.latest_version}</span> : null}
          {held && <span className={`sched-dot sched-dot-${mark.kind}`} aria-hidden="true" />}
          {held && <span className="sched-soft">{retired ? "retired" : mark.label}</span>}
          {!held && <span className="sched-soft">a yaml template — fork it to run it</span>}
        </div>

        {err && <div className="settings-error">Error: {err}</div>}
        <CaptureDisabledBadge def={def} />
        {entry.acl_owner?.token_retired && (
          <p className="settings-help console-notice">
            Fires as <code>{entry.acl_owner.subject}</code>; the token that wrote it is retired. Retire the
            schedule to stop it, or re-create it under another principal.
          </p>
        )}

        <div className="console-section-label">schedule</div>
        <MetaGrid
          rows={[
            ["cron", def?.schedule ? <code>{String(def.schedule)}</code> : def?.user_tier_schedules != null ? null : "(none)"],
            ["user_tier", def?.user_tier_schedules != null ? (def.user_tier as string) || "(not set)" : null],
            ["user_tier_schedules", def?.user_tier_schedules != null ? <code>{JSON.stringify(def.user_tier_schedules)}</code> : null],
            ["timezone", (def?.timezone as string) || "UTC"],
            ["enabled", def?.enabled === false ? "false (disabled)" : "true"],
            ["max_fires", def?.max_fires != null ? (Number(def.max_fires) === 0 ? "unbounded" : String(def.max_fires)) : null],
            ["concurrency_policy", def?.delivery !== "channel" ? (def?.concurrency_policy as string) || "forbid" : null],
            ["catch_up_max", Number(def?.catch_up_max ?? 0) === 0 ? "0 (collapse)" : String(def?.catch_up_max)],
          ]}
        />

        {held && (
          <>
            <div className="console-section-label">runs</div>
            <MetaGrid
              rows={[
                ["paused", isPaused ? (pausedText(state ?? undefined, Date.now()) === "until resumed" ? "until resumed" : timeValue(state?.paused_until)) : null],
                ["next run", timeValue(state?.next_run_at)],
                ["last run", timeValue(state?.last_run_at)],
                [
                  "last status",
                  state?.last_status ? (
                    <span className={`status-chip status-${state.last_status}`}>{state.last_status}</span>
                  ) : null,
                ],
                ["last error", state?.last_error ? <code>{state.last_error}</code> : null],
                ["last run id", state?.last_run_id ? <Link to={`/agents?run=${encodeURIComponent(state.last_run_id)}`}><code>{state.last_run_id}</code></Link> : null],
                ["fire count", state?.fire_count != null ? String(state.fire_count) : null],
                ["last claim", state?.slot_at ? `slot ${state.slot_at}${state.claimed_by ? ` by ${state.claimed_by}` : ""}` : null],
                ["catching up until", state?.catch_up_until ? timeValue(state.catch_up_until) : null],
                ["missed slots", state?.missed_slots ? `${state.missed_slots} dropped by the last outage` : null],
              ]}
            />
          </>
        )}

        {/* What the schedule is running now. A run outlives the tick that started
            it, so a long job shows here until it ends. */}
        {state?.active_runs && state.active_runs.length > 0 && (
          <>
            <div className="console-section-label">running now</div>
            <ul className="schedule-lineage">
              {state.active_runs.map((r) => (
                <li key={r.run_id} className="schedule-lineage-row">
                  <Link to={`/agents?run=${encodeURIComponent(r.run_id)}`}>
                    <code className="schedule-lineage-defid">{r.run_id}</code>
                  </Link>
                  <span>slot {r.slot_at}</span>
                  {r.catch_up && <span className="console-mark">catch-up</span>}
                  {r.claimed_by && <span className="console-mark">{r.claimed_by}</span>}
                </li>
              ))}
            </ul>
          </>
        )}

        <div className="console-section-label">identity</div>
        <MetaGrid
          rows={[
            ["user_id", (def?.user_id as string) || "—"],
            ["user_credentials", credKeys.length > 0 ? credKeys.map((k) => `${k}: ••••`).join(", ") : null],
            ["owner", entry.acl_owner ? entry.acl_owner.subject : null],
            ["def_id", entry.active_def_id ? <code>{entry.active_def_id}</code> : null],
          ]}
        />

        {/* on_complete hooks — editable when the schedule has a substrate-side
            def_id; display-only otherwise. */}
        <ScheduleHookList
          hooks={(Array.isArray(def?.on_complete) ? def.on_complete : []) as Array<Record<string, unknown>>}
          activeDefID={entry.in_substrate ? entry.active_def_id : undefined}
          onMutated={onMutated}
        />

        {/* Every version of this name; an older one can be made active again. */}
        {substrateVersions.length > 1 && (
          <>
            <div className="console-section-label">versions</div>
            <ul className="schedule-lineage">
              {substrateVersions.map((v) => (
                <li
                  key={v.def_id}
                  className={`schedule-lineage-row${v.def_id === entry.active_def_id ? " schedule-lineage-active" : ""}`}
                >
                  <span className="schedule-lineage-version">v{v.version}</span>
                  <code className="schedule-lineage-defid">{v.def_id}</code>
                  {v.def_id === entry.active_def_id && <span className="console-mark">active</span>}
                  {v.bootstrapped_from_static && <span className="console-mark">bootstrapped</span>}
                  {v.retired && <span className="console-mark console-mark-warn">retired</span>}
                  {v.def_id !== entry.active_def_id && !v.retired && (
                    <button
                      type="button"
                      className="console-btn"
                      onClick={() => handleActivate(v.def_id)}
                      disabled={busy}
                      title="Fork from this version with auto-promote so it becomes the active def"
                    >
                      Activate
                    </button>
                  )}
                </li>
              ))}
            </ul>
          </>
        )}
      </div>
    </div>
  );
}
