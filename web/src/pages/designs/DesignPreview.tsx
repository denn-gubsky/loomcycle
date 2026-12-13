import { useState, type CSSProperties } from "react";
import type { ResolvedDesign } from "../../api";
import { useAgentsT } from "../../i18n/agents";

// DesignPreview draws a resolved design the way a surface would, at a glance:
// type, spacing, corners, the theme's colours, its tones and its chart series.
// Every value comes from the server's check (op=check), already normalised —
// a colour as #rrggbb[aa], a length in px, a font role as its stack — and is
// set through React's style objects (the CSSOM, never a stylesheet), so no
// text an author typed reaches a style.

const TONES = ["good", "warn", "bad", "info"] as const;

export function previewThemeOf(design: ResolvedDesign, wanted: string): string {
  if (design.themes[wanted]) return wanted;
  const def = design.default_theme;
  if (def && design.themes[def]) return def;
  return design.theme_order[0] ?? "";
}

export default function DesignPreview({ design }: { design: ResolvedDesign }) {
  const t = useAgentsT();
  const [wanted, setWanted] = useState("");
  const theme = previewThemeOf(design, wanted);
  const tok = design.tokens;
  const col = design.themes[theme]?.tokens ?? {};

  const page: CSSProperties = {
    background: col["bg"],
    color: col["fg"],
    fontFamily: tok["font-body"],
    fontSize: tok["size-base"],
    lineHeight: tok["line-height"],
    fontWeight: Number(tok["weight-body"]) || undefined,
    padding: tok["page-pad"],
    borderRadius: tok["radius"],
    border: `${tok["border-width"] ?? "1px"} solid ${col["border"] ?? "transparent"}`,
  };
  const heading: CSSProperties = {
    fontFamily: tok["font-heading"],
    fontSize: tok["size-h2"],
    fontWeight: Number(tok["weight-heading"]) || undefined,
    letterSpacing: tok["heading-tracking"],
    margin: 0,
  };
  const card: CSSProperties = {
    background: col["surface"],
    border: `${tok["border-width"] ?? "1px"} solid ${col["border"] ?? "transparent"}`,
    borderRadius: tok["radius"],
    padding: tok["pad"],
    marginTop: tok["gap"],
  };
  const button: CSSProperties = {
    background: col["accent"],
    color: col["accent-fg"],
    border: "none",
    borderRadius: tok["radius-control"],
    padding: `${tok["space-unit"] ?? "4px"} ${tok["pad"] ?? "12px"}`,
    fontFamily: tok["font-body"],
    fontSize: tok["size-base"],
    outline: `2px solid ${col["focus"] ?? "transparent"}`,
    outlineOffset: "2px",
    marginTop: tok["gap"],
  };

  return (
    <div className="designs-preview">
      <div className="designs-preview-themes" role="radiogroup" aria-label={t("agents.designs.theme")}>
        {design.theme_order.map((name) => (
          <button
            key={name}
            type="button"
            role="radio"
            aria-checked={name === theme}
            className={name === theme ? "console-btn console-primary" : "console-btn"}
            onClick={() => setWanted(name)}
          >
            {design.themes[name]?.label || name}
          </button>
        ))}
      </div>
      <div className="designs-preview-page" style={page} data-testid="design-preview-page">
        <h3 style={heading}>{t("agents.designs.sampleHeading")}</h3>
        <p style={{ margin: 0 }}>{t("agents.designs.sampleBody")}</p>
        <p style={{ margin: 0, color: col["muted"], fontSize: tok["size-sm"] }}>{t("agents.designs.sampleMuted")}</p>
        <button type="button" style={button} tabIndex={-1}>
          {t("agents.designs.sampleButton")}
        </button>
        <div style={card}>
          <span style={{ fontFamily: tok["font-numeric"], fontSize: tok["size-h3"] }}>1 234,5</span>
          <div>{t("agents.designs.sampleCard")}</div>
        </div>
        <div style={{ marginTop: tok["gap"] }}>
          <div style={{ color: col["muted"], fontSize: tok["size-sm"] }}>{t("agents.designs.tones")}</div>
          <div className="designs-preview-row">
            {TONES.map((tone) => (
              <span key={tone} className="designs-preview-tone" style={{ color: col[tone], borderColor: col[tone] }}>
                {t(`agents.designs.tone.${tone}`)}
              </span>
            ))}
          </div>
        </div>
        <div style={{ marginTop: tok["gap"] }}>
          <div style={{ color: col["muted"], fontSize: tok["size-sm"] }}>{t("agents.designs.series")}</div>
          <div className="designs-preview-row" data-testid="design-preview-series">
            {Array.from({ length: 8 }, (_, i) => (
              <span
                key={i}
                className="designs-preview-swatch"
                style={{ background: col[`series-${i + 1}`], height: `${12 + i * 4}px` }}
              />
            ))}
          </div>
        </div>
      </div>
    </div>
  );
}
