import { useCallback, useEffect, useRef, useState } from "react";
import {
  BUILTIN_DESIGNS,
  checkDesign,
  getDesign,
  listDesigns,
  listDesignVersions,
  promoteDesign,
  retireDesign,
  saveDesign,
  type DesignNameSummary,
  type DesignVersion,
  type ResolvedDesign,
} from "../api";
import ErrorNotice from "../components/ErrorNotice";
import { useAgentsT } from "../i18n/agents";
import DesignPreview from "./designs/DesignPreview";
import FontsPanel from "./designs/FontsPanel";

// DesignsView (/designs, RFC HM Amendment 4 §A4.9) — the tenant's own FluidUI
// design systems. The list on the left is the tenant's designs (server-side
// tenant scoping); the editor on the right holds one whole design as JSON,
// started from a built-in or a stored version, with a live preview drawn from
// the server's own check of the text (op=check), so the preview and a save
// are refused for the same reason in the same words. A save stores a new
// version: create for a design with no active version, fork over the active
// one otherwise.

const CHECK_DELAY_MS = 400;

type Check =
  | { state: "idle" }
  | { state: "checking" }
  | { state: "ok"; resolved: ResolvedDesign }
  | { state: "notJSON"; message: string }
  | { state: "refused"; error: unknown };

export function parseDesignText(text: string): { ok: true; value: unknown } | { ok: false; message: string } {
  try {
    return { ok: true, value: JSON.parse(text) };
  } catch (e) {
    return { ok: false, message: e instanceof Error ? e.message : String(e) };
  }
}

export default function DesignsView() {
  const t = useAgentsT();
  const [names, setNames] = useState<DesignNameSummary[]>([]);
  const [listErr, setListErr] = useState<unknown>(null);
  const [selected, setSelected] = useState<string>("");
  const [versions, setVersions] = useState<DesignVersion[]>([]);
  const [name, setName] = useState("");
  const [startFrom, setStartFrom] = useState<string>("loom");
  const [text, setText] = useState("");
  const [reason, setReason] = useState("");
  const [promote, setPromote] = useState(true);
  const [check, setCheck] = useState<Check>({ state: "idle" });
  const [actionErr, setActionErr] = useState<unknown>(null);
  const [flash, setFlash] = useState("");
  const [busy, setBusy] = useState(false);

  const refreshNames = useCallback(async () => {
    try {
      setNames(await listDesigns());
      setListErr(null);
    } catch (e) {
      setListErr(e);
    }
  }, []);

  useEffect(() => {
    void refreshNames();
  }, [refreshNames]);

  const loadVersions = useCallback(async (design: string) => {
    if (!design) {
      setVersions([]);
      return;
    }
    try {
      setVersions(await listDesignVersions(design));
    } catch (e) {
      setActionErr(e);
    }
  }, []);

  const loadInto = useCallback(async (by: { def_id: string } | { name: string }) => {
    setActionErr(null);
    try {
      const got = await getDesign(by);
      const body = { ...(got.definition ?? {}) };
      // A built-in carries its own name; a stored design is saved under the
      // name in the box, so the body need not repeat it.
      delete (body as Record<string, unknown>).name;
      setText(JSON.stringify(body, null, 2));
    } catch (e) {
      setActionErr(e);
    }
  }, []);

  const openDesign = (d: DesignNameSummary) => {
    setSelected(d.name);
    setName(d.name);
    setFlash("");
    setPromote(!d.active_def_id);
    void loadVersions(d.name);
    void loadInto(d.active_def_id ? { def_id: d.active_def_id } : { name: d.name });
  };

  const newDesign = () => {
    setSelected("");
    setName("");
    setVersions([]);
    setFlash("");
    setPromote(true);
    void loadInto({ name: startFrom });
  };

  // The live preview: the server checks the text a moment after the last key.
  const seq = useRef(0);
  useEffect(() => {
    if (text.trim() === "") {
      setCheck({ state: "idle" });
      return;
    }
    const parsed = parseDesignText(text);
    if (!parsed.ok) {
      setCheck({ state: "notJSON", message: parsed.message });
      return;
    }
    const mine = ++seq.current;
    setCheck({ state: "checking" });
    const timer = setTimeout(() => {
      checkDesign(parsed.value, name || undefined)
        .then((res) => {
          if (seq.current === mine) setCheck({ state: "ok", resolved: res.resolved });
        })
        .catch((e) => {
          if (seq.current === mine) setCheck({ state: "refused", error: e });
        });
    }, CHECK_DELAY_MS);
    return () => clearTimeout(timer);
  }, [text, name]);

  const activeOf = (design: string) => names.find((n) => n.name === design)?.active_def_id;

  const save = async () => {
    const parsed = parseDesignText(text);
    if (!parsed.ok || !name) return;
    setBusy(true);
    setActionErr(null);
    setFlash("");
    try {
      const op = activeOf(name) ? "fork" : "create";
      const row = await saveDesign(op, name, parsed.value, reason, promote);
      setFlash(t("agents.designs.saved", { n: row.version }));
      setSelected(name);
      setReason("");
      await refreshNames();
      await loadVersions(name);
    } catch (e) {
      setActionErr(e);
    } finally {
      setBusy(false);
    }
  };

  const act = async (call: () => Promise<unknown>) => {
    setActionErr(null);
    setFlash("");
    try {
      await call();
      await refreshNames();
      await loadVersions(selected);
    } catch (e) {
      setActionErr(e);
    }
  };

  const active = activeOf(selected);

  return (
    <div className="console-page designs-page">
      <div className="console-toolbar">
        <h2 className="console-title">{t("agents.designs.title")}</h2>
        <span className="settings-help">{t("agents.designs.subtitle")}</span>
      </div>
      <div className="designs-layout">
        <aside className="designs-list">
          <div className="console-section-label">{t("agents.designs.list")}</div>
          <ErrorNotice error={listErr} />
          {names.length === 0 && !listErr && <p className="settings-help">{t("agents.designs.empty")}</p>}
          <ul>
            {names.map((d) => (
              <li key={d.name}>
                <button
                  type="button"
                  className={d.name === selected ? "designs-item designs-item-selected" : "designs-item"}
                  aria-current={d.name === selected}
                  onClick={() => openDesign(d)}
                >
                  <span className="mono">{d.name}</span>
                  <span className="settings-help">
                    {d.active_def_id
                      ? t("agents.designs.activeVersion", { n: d.active_version ?? d.latest_version })
                      : t("agents.designs.noActive")}
                  </span>
                </button>
              </li>
            ))}
          </ul>
          <div className="designs-start">
            <label>
              {t("agents.designs.startFrom")}{" "}
              <select value={startFrom} onChange={(e) => setStartFrom(e.target.value)}>
                {BUILTIN_DESIGNS.map((b) => (
                  <option key={b} value={b}>
                    {b}
                  </option>
                ))}
              </select>
            </label>
            <button type="button" className="console-btn console-primary" onClick={newDesign}>
              {t("agents.designs.new")}
            </button>
          </div>
        </aside>

        <section className="designs-editor">
          <label className="designs-field">
            {t("agents.designs.name")}
            <input
              className="mono"
              value={name}
              onChange={(e) => setName(e.target.value)}
              disabled={selected !== ""}
              /* i18n-allow: example design name */ placeholder="acme"
            />
          </label>
          <label className="designs-field">
            {t("agents.designs.reason")}
            <input value={reason} onChange={(e) => setReason(e.target.value)} />
          </label>
          <label className="designs-field">
            {t("agents.designs.body")}
            <textarea
              className="mono designs-json"
              value={text}
              spellCheck={false}
              rows={24}
              onChange={(e) => setText(e.target.value)}
            />
          </label>
          <label className="designs-check">
            <input type="checkbox" checked={promote} onChange={(e) => setPromote(e.target.checked)} />{" "}
            {t("agents.designs.promote")}
          </label>
          <div className="designs-actions">
            <button
              type="button"
              className="console-btn console-primary"
              disabled={busy || !name || check.state === "notJSON" || check.state === "refused"}
              onClick={() => void save()}
            >
              {t("agents.designs.save")}
            </button>
            {flash && <span className="settings-help">{flash}</span>}
          </div>
          <ErrorNotice error={actionErr} />
          <p className="settings-help">{t("agents.designs.pinned")}</p>

          {versions.length > 0 && (
            <div className="designs-versions">
              <div className="console-section-label">{t("agents.designs.versions")}</div>
              <ul>
                {versions.map((v) => (
                  <li key={v.def_id}>
                    <span className="mono">{t("agents.designs.version", { n: v.version })}</span>{" "}
                    {v.def_id === active && <span className="console-mark">{t("agents.designs.active")}</span>}{" "}
                    {v.retired && <span className="console-mark">{t("agents.designs.retired")}</span>}{" "}
                    {v.description && <span className="settings-help">{v.description}</span>}{" "}
                    <button type="button" className="console-btn" onClick={() => void loadInto({ def_id: v.def_id })}>
                      {t("agents.designs.editVersion")}
                    </button>
                    {!v.retired && v.def_id !== active && (
                      <button type="button" className="console-btn" onClick={() => void act(() => promoteDesign(v.def_id))}>
                        {t("agents.designs.promoteVersion")}
                      </button>
                    )}
                    {v.retired ? (
                      <button type="button" className="console-btn" onClick={() => void act(() => retireDesign(v.def_id, false))}>
                        {t("agents.designs.unretireVersion")}
                      </button>
                    ) : (
                      <button
                        type="button"
                        className="console-btn danger"
                        onClick={() => {
                          if (window.confirm(t("agents.designs.retireConfirm", { n: v.version, name: v.name }))) {
                            void act(() => retireDesign(v.def_id, true));
                          }
                        }}
                      >
                        {t("agents.designs.retireVersion")}
                      </button>
                    )}
                  </li>
                ))}
              </ul>
            </div>
          )}
        </section>

        <section className="designs-preview-pane" aria-live="polite">
          <div className="console-section-label">{t("agents.designs.preview")}</div>
          {check.state === "checking" && <p className="settings-help">{t("agents.designs.checking")}</p>}
          {check.state === "notJSON" && (
            <p className="settings-error">{t("agents.designs.notJSON", { error: check.message })}</p>
          )}
          {check.state === "refused" && (
            <div>
              <p className="settings-help">{t("agents.designs.refused")}</p>
              <ErrorNotice error={check.error} />
            </div>
          )}
          {check.state === "ok" && <DesignPreview design={check.resolved} />}
        </section>
      </div>
      <FontsPanel />
    </div>
  );
}
