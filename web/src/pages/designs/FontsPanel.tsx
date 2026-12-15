import { useCallback, useEffect, useRef, useState } from "react";
import {
  getFontFace,
  listFonts,
  listFontVersions,
  promoteFont,
  retireFont,
  saveFont,
  type FontFaceUpload,
  type FontNameSummary,
  type FontVersion,
} from "../../api";
import ErrorNotice from "../../components/ErrorNotice";
import { useAgentsT } from "../../i18n/agents";

// FontsPanel (RFC HM Amendment 5 §A5.1) — the tenant's own WOFF2 fonts, on the
// Design systems page. A tenant operator picks .woff2 files, gives each face a
// weight, style and optional unicode-range, writes the license, and sees each
// face drawn before saving. The preview loads the bytes into the page's own
// FontFace set from an ArrayBuffer, so no font URL is made or fetched and the
// file never leaves the Web UI before the save. The server checks every file
// again (WOFF2 container, bounds, the tenant's quota) and is the authority.

const MAX_FACE_BYTES = 1 << 20;
const MAX_FACES = 8;
const WEIGHTS = [100, 200, 300, 400, 500, 600, 700, 800, 900];

// FaceRow is one face in the editor: a picked file (bytes held locally) or a
// stored face named by its hash.
interface FaceRow {
  key: string;
  label: string;
  weight: number;
  style: "normal" | "italic";
  unicodeRange: string;
  bytes?: ArrayBuffer;
  sha256?: string;
  problem?: string;
}

let previewSeq = 0;

// woff2Problem is the editor's quick look at a picked file; the server's
// check is the one that counts.
export function woff2Problem(bytes: ArrayBuffer): "tooLarge" | "notWoff2" | undefined {
  if (bytes.byteLength > MAX_FACE_BYTES) return "tooLarge";
  const sig = new Uint8Array(bytes.slice(0, 4));
  if (sig.length < 4 || String.fromCharCode(...sig) !== "wOF2") return "notWoff2";
  return undefined;
}

function toBase64(bytes: ArrayBuffer): string {
  const u8 = new Uint8Array(bytes);
  let s = "";
  for (let i = 0; i < u8.length; i += 0x8000) {
    s += String.fromCharCode(...u8.subarray(i, i + 0x8000));
  }
  return btoa(s);
}

function fromBase64(b64: string): ArrayBuffer {
  const s = atob(b64);
  const u8 = new Uint8Array(s.length);
  for (let i = 0; i < s.length; i++) u8[i] = s.charCodeAt(i);
  return u8.buffer;
}

// FacePreview draws sample text in one face, loaded from its bytes into the
// document's font set under a private family name, and removed again.
function FacePreview({ bytes, weight, style, sample }: { bytes?: ArrayBuffer; weight: number; style: string; sample: string }) {
  const [family, setFamily] = useState<string>("");
  useEffect(() => {
    if (!bytes || typeof FontFace === "undefined" || !document.fonts) return undefined;
    const name = `lc-font-preview-${++previewSeq}`;
    const face = new FontFace(name, bytes.slice(0), { weight: String(weight), style });
    let alive = true;
    face
      .load()
      .then(() => {
        if (!alive) return;
        document.fonts.add(face);
        setFamily(name);
      })
      .catch(() => alive && setFamily(""));
    return () => {
      alive = false;
      document.fonts.delete(face);
    };
  }, [bytes, weight, style]);
  return (
    <p className="fonts-sample" style={family ? { fontFamily: `"${family}"`, fontWeight: weight, fontStyle: style } : undefined}>
      {sample}
    </p>
  );
}

export default function FontsPanel() {
  const t = useAgentsT();
  const [names, setNames] = useState<FontNameSummary[]>([]);
  const [usage, setUsage] = useState<{ used: number; limit: number }>({ used: 0, limit: 0 });
  const [listErr, setListErr] = useState<unknown>(null);
  const [selected, setSelected] = useState("");
  const [versions, setVersions] = useState<FontVersion[]>([]);
  const [name, setName] = useState("");
  const [family, setFamily] = useState("");
  const [license, setLicense] = useState("");
  const [reason, setReason] = useState("");
  const [promote, setPromote] = useState(true);
  const [faces, setFaces] = useState<FaceRow[]>([]);
  const [actionErr, setActionErr] = useState<unknown>(null);
  const [flash, setFlash] = useState("");
  const [busy, setBusy] = useState(false);
  const fileInput = useRef<HTMLInputElement>(null);

  const refresh = useCallback(async () => {
    try {
      const res = await listFonts();
      setNames(res.names);
      setUsage({ used: res.used_bytes, limit: res.limit_bytes });
      setListErr(null);
    } catch (e) {
      setListErr(e);
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const openFont = async (font: string) => {
    setSelected(font);
    setActionErr(null);
    setFlash("");
    try {
      const vs = await listFontVersions(font);
      setVersions(vs);
      const v = vs.find((x) => x.def_id === names.find((n) => n.name === font)?.active_def_id) ?? vs[0];
      if (!v) return;
      setName(v.name);
      setFamily(v.definition.family);
      setLicense(v.definition.license);
      setPromote(false);
      const rows: FaceRow[] = await Promise.all(
        v.definition.faces.map(async (f) => {
          let bytes: ArrayBuffer | undefined;
          try {
            bytes = fromBase64((await getFontFace(f.sha256)).data);
          } catch {
            bytes = undefined;
          }
          return {
            key: f.sha256 + f.weight + f.style + (f.unicode_range ?? ""),
            label: f.sha256.slice(0, 12),
            weight: f.weight,
            style: f.style,
            unicodeRange: f.unicode_range ?? "",
            sha256: f.sha256,
            bytes,
          };
        }),
      );
      setFaces(rows);
    } catch (e) {
      setActionErr(e);
    }
  };

  const newFont = () => {
    setSelected("");
    setVersions([]);
    setName("");
    setFamily("");
    setLicense("");
    setReason("");
    setPromote(true);
    setFaces([]);
    setActionErr(null);
    setFlash("");
  };

  const addFiles = async (files: FileList | null) => {
    if (!files) return;
    const rows: FaceRow[] = [];
    for (const file of Array.from(files)) {
      const bytes = await file.arrayBuffer();
      const problem = woff2Problem(bytes);
      rows.push({
        key: `${file.name}-${++previewSeq}`,
        label: file.name,
        weight: /bold/i.test(file.name) ? 700 : 400,
        style: /italic/i.test(file.name) ? "italic" : "normal",
        unicodeRange: "",
        bytes,
        problem: problem === "tooLarge" ? t("agents.fonts.tooLarge") : problem ? t("agents.fonts.notWoff2") : undefined,
      });
    }
    setFaces((prev) => [...prev, ...rows].slice(0, MAX_FACES));
    if (fileInput.current) fileInput.current.value = "";
  };

  const updateFace = (key: string, patch: Partial<FaceRow>) =>
    setFaces((prev) => prev.map((f) => (f.key === key ? { ...f, ...patch } : f)));

  const save = async () => {
    setBusy(true);
    setActionErr(null);
    setFlash("");
    try {
      const upload: FontFaceUpload[] = faces.map((f) => ({
        weight: f.weight,
        style: f.style,
        ...(f.unicodeRange.trim() ? { unicode_range: f.unicodeRange.trim() } : {}),
        ...(f.sha256 ? { sha256: f.sha256 } : { data: toBase64(f.bytes ?? new ArrayBuffer(0)) }),
      }));
      const exists = names.some((n) => n.name === name && n.active_def_id);
      const v = await saveFont(exists ? "fork" : "create", {
        name,
        family,
        license,
        faces: upload,
        description: reason,
        promote,
      });
      setFlash(t("agents.fonts.saved", { n: v.version }));
      await refresh();
      setSelected(name);
      setVersions(await listFontVersions(name));
    } catch (e) {
      setActionErr(e);
    } finally {
      setBusy(false);
    }
  };

  const act = async (fn: () => Promise<unknown>) => {
    setActionErr(null);
    try {
      await fn();
      await refresh();
      if (selected) setVersions(await listFontVersions(selected));
    } catch (e) {
      setActionErr(e);
    }
  };

  const active = names.find((n) => n.name === selected)?.active_def_id;
  const mib = (n: number) => (n / (1 << 20)).toFixed(1);
  const canSave = !busy && name && family && license.trim() && faces.length > 0 && faces.every((f) => !f.problem);

  return (
    <section className="fonts-panel" aria-labelledby="fonts-title">
      <div className="console-toolbar">
        <h3 className="console-title" id="fonts-title">
          {t("agents.fonts.title")}
        </h3>
        <span className="settings-help">{t("agents.fonts.subtitle")}</span>
        {usage.limit > 0 && (
          <span className="settings-help">{t("agents.fonts.usage", { used: mib(usage.used), limit: mib(usage.limit) })}</span>
        )}
      </div>
      <ErrorNotice error={listErr} />
      <div className="fonts-layout">
        <aside className="designs-list">
          {names.length === 0 && !listErr && <p className="settings-help">{t("agents.fonts.empty")}</p>}
          <ul>
            {names.map((f) => (
              <li key={f.name}>
                <button
                  type="button"
                  className={f.name === selected ? "designs-item designs-item-selected" : "designs-item"}
                  aria-current={f.name === selected}
                  onClick={() => void openFont(f.name)}
                >
                  <span className="mono">{f.name}</span>
                  <span className="settings-help">
                    {f.active_def_id
                      ? t("agents.designs.activeVersion", { n: f.active_version ?? f.latest_version })
                      : t("agents.designs.noActive")}
                  </span>
                </button>
              </li>
            ))}
          </ul>
          <button type="button" className="console-btn console-primary" onClick={newFont}>
            {t("agents.fonts.new")}
          </button>
        </aside>

        <div className="fonts-editor">
          <label className="designs-field">
            {t("agents.designs.name")}
            <input
              className="mono"
              value={name}
              onChange={(e) => setName(e.target.value)}
              disabled={selected !== ""}
              /* i18n-allow: example font name */ placeholder="acme-sans"
            />
          </label>
          <label className="designs-field">
            {t("agents.fonts.family")}
            <input value={family} onChange={(e) => setFamily(e.target.value)} />
          </label>
          <label className="designs-field">
            {t("agents.fonts.license")}
            <input
              value={license}
              onChange={(e) => setLicense(e.target.value)}
              /* i18n-allow: SPDX licence id */ placeholder="OFL-1.1"
            />
          </label>
          <label className="designs-field">
            {t("agents.designs.reason")}
            <input value={reason} onChange={(e) => setReason(e.target.value)} />
          </label>
          <label className="designs-field">
            {t("agents.fonts.files")}
            <input
              ref={fileInput}
              type="file"
              accept=".woff2,font/woff2"
              multiple
              disabled={faces.length >= MAX_FACES}
              onChange={(e) => void addFiles(e.target.files)}
            />
          </label>
          <p className="settings-help">{t("agents.fonts.bounds")}</p>

          <ul className="fonts-faces">
            {faces.map((f) => (
              <li key={f.key} className="fonts-face">
                <div className="fonts-face-head">
                  <span className="mono">{f.label}</span>
                  <select
                    aria-label={t("agents.fonts.weight")}
                    value={f.weight}
                    onChange={(e) => updateFace(f.key, { weight: Number(e.target.value) })}
                  >
                    {WEIGHTS.map((w) => (
                      <option key={w} value={w}>
                        {w}
                      </option>
                    ))}
                  </select>
                  <select
                    aria-label={t("agents.fonts.style")}
                    value={f.style}
                    onChange={(e) => updateFace(f.key, { style: e.target.value as FaceRow["style"] })}
                  >
                    <option value="normal">{t("agents.fonts.styleNormal")}</option>
                    <option value="italic">{t("agents.fonts.styleItalic")}</option>
                  </select>
                  <input
                    className="mono"
                    aria-label={t("agents.fonts.unicodeRange")}
                    value={f.unicodeRange}
                    onChange={(e) => updateFace(f.key, { unicodeRange: e.target.value })}
                    /* i18n-allow: CSS unicode-range example */ placeholder="U+0000-00FF"
                  />
                  <button
                    type="button"
                    className="console-btn"
                    onClick={() => setFaces((prev) => prev.filter((x) => x.key !== f.key))}
                  >
                    {t("agents.fonts.remove")}
                  </button>
                </div>
                {f.problem ? (
                  <p className="settings-error">{f.problem}</p>
                ) : (
                  <FacePreview bytes={f.bytes} weight={f.weight} style={f.style} sample={t("agents.fonts.sample")} />
                )}
              </li>
            ))}
          </ul>

          <label className="designs-check">
            <input type="checkbox" checked={promote} onChange={(e) => setPromote(e.target.checked)} />{" "}
            {t("agents.designs.promote")}
          </label>
          <div className="designs-actions">
            <button type="button" className="console-btn console-primary" disabled={!canSave} onClick={() => void save()}>
              {t("agents.designs.save")}
            </button>
            {flash && <span className="settings-help">{flash}</span>}
          </div>
          <ErrorNotice error={actionErr} />

          {versions.length > 0 && (
            <div className="designs-versions">
              <div className="console-section-label">{t("agents.designs.versions")}</div>
              <ul>
                {versions.map((v) => (
                  <li key={v.def_id}>
                    <span className="mono">{t("agents.designs.version", { n: v.version })}</span>{" "}
                    {v.def_id === active && <span className="console-mark">{t("agents.designs.active")}</span>}{" "}
                    {v.retired && <span className="console-mark">{t("agents.designs.retired")}</span>}{" "}
                    <span className="settings-help">
                      {t("agents.fonts.versionLine", { family: v.definition.family, license: v.definition.license, n: v.definition.faces.length })}
                    </span>{" "}
                    {!v.retired && v.def_id !== active && (
                      <button type="button" className="console-btn" onClick={() => void act(() => promoteFont(v.def_id))}>
                        {t("agents.designs.promoteVersion")}
                      </button>
                    )}
                    {v.retired ? (
                      <button type="button" className="console-btn" onClick={() => void act(() => retireFont(v.def_id, false))}>
                        {t("agents.designs.unretireVersion")}
                      </button>
                    ) : (
                      <button
                        type="button"
                        className="console-btn danger"
                        onClick={() => {
                          if (window.confirm(t("agents.fonts.retireConfirm", { n: v.version, name: v.name }))) {
                            void act(() => retireFont(v.def_id, true));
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
        </div>
      </div>
    </section>
  );
}
