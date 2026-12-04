import { type FormEvent, useEffect, useRef, useState } from "react";
import {
  createSnapshot,
  deleteSnapshot,
  exportSnapshotURL,
  getSnapshot,
  listSnapshots,
  restoreSnapshot,
  restoreSnapshotFromText,
  type SnapshotDetail,
  type SnapshotListEntry,
  type SnapshotRestoreResponse,
} from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { summarizeRestore } from "../lib/restoreSummary";
import { useFormat } from "@loomcycle/i18n";
import { useSystemT, type SystemT } from "../i18n/system";
import { captureFindings, displayName, findingText, formatBytes, sectionCounts, shortTime } from "./snapshots/model";

// SnapshotsView (/snapshots) captures, restores, exports and deletes runtime
// snapshots, laid out as the two-pane console of the other pages: the snapshots
// on the left under the capture and restore-from-file controls; the selected
// snapshot on the right, with what its envelope holds, section by section.
const POLL_MS = 10_000;

interface Flash {
  message: string;
  // Counts of rows a restore held back (refused, or written disabled).
  notRestored?: string;
  warnings?: string[];
}

// A flash the operator has to act on: it renders as a warning and stays up
// until dismissed or replaced, instead of fading after 8 s.
function needsAttention(f: Flash): boolean {
  return !!f.notRestored || (f.warnings?.length ?? 0) > 0;
}

function restoreFlash(resp: SnapshotRestoreResponse, t: SystemT): Flash {
  const summary = summarizeRestore(resp.restored, t);
  return { message: summary.restored, notRestored: summary.notRestored, warnings: resp.warnings };
}

// An envelope as the detail pane holds it: loaded, failed, or on its way.
type Envelope = { detail: SnapshotDetail } | { error: string } | "loading";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function SnapshotsView() {
  const t = useSystemT();
  const fmt = useFormat();
  const [rows, setRows] = useState<SnapshotListEntry[]>([]);
  const [listed, setListed] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.snapshots.collapsed.tree");
  const [captureBusy, setCaptureBusy] = useState(false);
  const [captureLabel, setCaptureLabel] = useState("");
  const [restoreBusy, setRestoreBusy] = useState(false);
  const [flash, setFlash] = useState<Flash | null>(null);
  // A snapshot never changes once captured, so its envelope is read once.
  const [envelopes, setEnvelopes] = useState<Record<string, Envelope>>({});
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  const refresh = async () => {
    try {
      setLoading(true);
      const resp = await listSnapshots();
      setRows(resp.entries ?? []);
      setListed(true);
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void refresh();
    const timer = setInterval(refresh, POLL_MS);
    return () => clearInterval(timer);
  }, []);

  // Auto-dismiss a flash after 8 s: long enough to read the per-section counts,
  // short enough that the page is clean again soon. One that needs attention stays.
  useEffect(() => {
    if (!flash || needsAttention(flash)) return;
    const timer = setTimeout(() => setFlash(null), 8_000);
    return () => clearTimeout(timer);
  }, [flash]);

  const selected = rows.find((r) => r.id === selectedId);

  // Open on the newest snapshot, and move to the next when the selected one goes.
  useEffect(() => {
    if (!selected && rows.length > 0) setSelectedId(rows[0]!.id);
  }, [rows, selected]);

  const selectedEnvelope = selected ? envelopes[selected.id] : undefined;
  useEffect(() => {
    if (!selected || selectedEnvelope) return;
    const id = selected.id;
    setEnvelopes((m) => ({ ...m, [id]: "loading" }));
    getSnapshot(id)
      .then((detail) => setEnvelopes((m) => ({ ...m, [id]: { detail } })))
      .catch((e) => setEnvelopes((m) => ({ ...m, [id]: { error: errText(e) } })));
  }, [selected, selectedEnvelope]);

  const doCapture = async (e: FormEvent) => {
    e.preventDefault();
    if (captureBusy) return;
    setCaptureBusy(true);
    try {
      const created = await createSnapshot(captureLabel.trim() || undefined);
      setRows((prev) => [
        {
          id: created.id,
          created_at: created.created_at,
          label: created.label,
          schema_version: created.schema_version,
          byte_size: created.byte_size,
        },
        ...prev,
      ]);
      setSelectedId(created.id);
      setCaptureLabel("");
      // The capture's warnings (a literal-looking credential in a captured
      // definition, a paused run parked on a pending interrupt) render in the
      // same list a restore's warnings do.
      setFlash({
        message: t("system.snapshots.captured", { id: created.id, size: formatBytes(created.byte_size, t, fmt) }),
        warnings: created.warnings,
      });
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    } finally {
      setCaptureBusy(false);
    }
  };

  const doDelete = async (s: SnapshotListEntry) => {
    if (!confirm(t("system.snapshots.confirmDelete", { name: displayName(s), id: s.id }))) return;
    try {
      await deleteSnapshot(s.id);
      const i = rows.findIndex((r) => r.id === s.id);
      const rest = rows.filter((r) => r.id !== s.id);
      setRows(rest);
      // The row below takes its place, or the one above when it was the last.
      setSelectedId(rest[Math.min(i, rest.length - 1)]?.id ?? null);
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    }
  };

  const restore = async (what: string, run: () => Promise<SnapshotRestoreResponse>) => {
    if (restoreBusy) return false;
    if (
      !confirm(t("system.snapshots.confirmRestore", { what }))
    )
      return false;
    setRestoreBusy(true);
    try {
      setFlash(restoreFlash(await run(), t));
      setErr(null);
      // The restore may have brought snapshots of its own.
      void refresh();
    } catch (e) {
      setErr(errText(e));
    } finally {
      setRestoreBusy(false);
    }
    return true;
  };

  const doRestoreFile = async (file: File) => {
    await restore(file.name, async () => restoreSnapshotFromText(await file.text()));
    // Reset the input, cancelled or not: the browser fires no change for the
    // same file chosen twice.
    if (fileInputRef.current) fileInputRef.current.value = "";
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {listed
            ? t("system.snapshots.count", { count: rows.length })
            : loading
              ? t("system.common.loading")
              : ""}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn"
            onClick={() => fileInputRef.current?.click()}
            disabled={restoreBusy}
            title={t("system.snapshots.restoreFileTitle")}
          >
            {restoreBusy ? t("system.snapshots.restoring") : t("system.snapshots.restoreFile")}
          </button>
          <input
            ref={fileInputRef}
            type="file"
            accept="application/json"
            hidden
            aria-label={t("system.snapshots.fileLabel")}
            onChange={(e) => {
              const f = e.target.files?.[0];
              if (f) void doRestoreFile(f);
            }}
          />
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void refresh()}
            title={t("system.snapshots.reload")}
            aria-label={t("system.snapshots.reload")}
          >
            ↻
          </button>
          <CollapseButton label={t("system.snapshots.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <form className="console-toolbar snapshot-capture" onSubmit={doCapture}>
        <input
          type="text"
          value={captureLabel}
          onChange={(e) => setCaptureLabel(e.target.value)}
          disabled={captureBusy}
          placeholder={t("system.snapshots.descriptionPlaceholder")}
          aria-label={t("system.snapshots.descriptionLabel")}
        />
        <button type="submit" className="console-btn" disabled={captureBusy} title={t("system.snapshots.captureTitle")}>
          {captureBusy ? t("system.snapshots.capturing") : t("system.snapshots.capture")}
        </button>
      </form>
      <div className="console-tree-box">
        {rows.length === 0 ? (
          <p className="console-tree-note">{listed ? t("system.snapshots.none") : t("system.common.loading")}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("system.snapshots.title")} onKeyDown={treeKeyDown}>
            {rows.map((s) => {
              const isSel = s.id === selected?.id;
              return (
                <TreeItem
                  key={s.id}
                  depth={0}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={isSel}
                  onSelect={() => setSelectedId(s.id)}
                  tabbable={isSel}
                  name={displayName(s)}
                  title={t("system.snapshots.rowTitle", { id: s.id, at: s.created_at })}
                  marks={
                    <span className="etree-marks">
                      <span className="console-mark" title={s.created_at}>
                        {shortTime(s.created_at)}
                      </span>
                    </span>
                  }
                  count={<span className="etree-count">{formatBytes(s.byte_size, t, fmt)}</span>}
                />
              );
            })}
          </ul>
        )}
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.snapshots.title")}</h2>
        <span className="settings-muted">{t("system.snapshots.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      {flash && (
        <div className={needsAttention(flash) ? "settings-warning snapshot-flash" : "settings-ok snapshot-flash"}>
          <strong>{flash.message}</strong>
          {flash.notRestored && <div>{flash.notRestored}</div>}
          {flash.warnings && flash.warnings.length > 0 && (
            <ul className="restore-warnings">
              {flash.warnings.map((w, i) => (
                <li key={i}>{w}</li>
              ))}
            </ul>
          )}
          {needsAttention(flash) && (
            <button type="button" className="console-btn snapshot-dismiss" onClick={() => setFlash(null)}>
              {t("system.snapshots.dismiss")}
            </button>
          )}
        </div>
      )}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={400}
        storageKey="loomcycle.split.snapshots"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.snapshots.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {selected ? (
            <SnapshotDetailPane
              snapshot={selected}
              envelope={selectedEnvelope}
              restoreBusy={restoreBusy}
              onRestore={() => void restore(`${displayName(selected)} (${selected.id})`, () => restoreSnapshot(selected.id))}
              onDelete={() => void doDelete(selected)}
            />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: t("system.snapshots.title") }]} />
              <div className="console-detail-body">
                <SnapshotsAbout />
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function SnapshotsAbout() {
  const t = useSystemT();
  return <p className="settings-help">{t("system.snapshots.about")}</p>;
}

function SnapshotDetailPane({
  snapshot: s,
  envelope,
  restoreBusy,
  onRestore,
  onDelete,
}: {
  snapshot: SnapshotListEntry;
  envelope: Envelope | undefined;
  restoreBusy: boolean;
  onRestore: () => void;
  onDelete: () => void;
}) {
  const t = useSystemT();
  const fmt = useFormat();
  const env = envelope && envelope !== "loading" && "detail" in envelope ? envelope.detail.json_content : undefined;
  const sections = sectionCounts(env);
  const full = sections.filter((x) => x.count > 0);
  const empty = sections.filter((x) => x.count === 0);
  const findings = captureFindings(env);

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("system.snapshots.title") }, { label: displayName(s), title: s.id }]}
        actions={
          <>
            <a className="console-btn" href={exportSnapshotURL(s.id)} download={`${s.id}.json`} title={t("system.snapshots.exportTitle")}>
              {t("system.snapshots.export")}
            </a>
            <button
              type="button"
              className="console-btn"
              onClick={onRestore}
              disabled={restoreBusy}
              title={t("system.snapshots.restoreTitle")}
            >
              {t("system.snapshots.restore")}
            </button>
            <button type="button" className="console-btn" onClick={onDelete} title={t("system.snapshots.deleteTitle")}>
              {t("system.snapshots.delete")}
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.snapshots.meta.id"), <code key="id">{s.id}</code>],
            [t("system.snapshots.meta.description"), s.label || null],
            [t("system.snapshots.meta.captured"), s.created_at],
            [t("system.snapshots.meta.size"), formatBytes(s.byte_size, t, fmt)],
            [t("system.snapshots.meta.schema"), `v${s.schema_version}`],
            [
              t("system.snapshots.meta.checksum"),
              env ? (env.checksum ? t("system.snapshots.checksumVerified") : t("system.snapshots.checksumNone")) : null,
            ],
          ]}
        />
        {findings.length > 0 && (
          <div className="settings-warning">
            {t("system.snapshots.findings", { count: findings.length })}
            <ul className="restore-warnings">
              {findings.map((f, i) => (
                <li key={i}>{findingText(f, t)}</li>
              ))}
            </ul>
          </div>
        )}
        <div className="console-section-label">{t("system.snapshots.contents")}</div>
        {envelope === undefined || envelope === "loading" ? (
          <p className="settings-muted">{t("system.snapshots.reading")}</p>
        ) : "error" in envelope ? (
          <div className="settings-error">{envelope.error}</div>
        ) : full.length === 0 ? (
          <p className="settings-muted">{t("system.snapshots.allEmpty")}</p>
        ) : (
          <MetaGrid rows={full.map((x) => [x.key, fmt.number(x.count)])} />
        )}
        {env && empty.length > 0 && (
          <p className="settings-muted snapshot-empty-sections">
            {t("system.snapshots.emptySections", { sections: empty.map((x) => x.key).join(", ") })}
          </p>
        )}
        <div className="console-section-label">{t("system.snapshots.aboutLabel")}</div>
        <SnapshotsAbout />
      </div>
    </div>
  );
}
