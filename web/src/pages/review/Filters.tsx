import { useEffect, useState } from "react";
import type { ReviewFilter } from "../../api";
import { auditFilter } from "../../lib/review";
import { useKnowledgeT } from "../../i18n/knowledge";
import { knowledgeReview } from "../../i18n/en/knowledge/review";

// The queue's server filters: the full form, folded under the toolbar until asked
// for, and the active filters as chips that stay in view while the form is folded —
// so the list is never pushed down by thirteen fields to know what it shows.

// The text fields, in form order; each one's label is the catalog's
// knowledge.review.filter.<key>. A placeholder is an example value, not words.
const FILTER_FIELDS: { key: keyof ReviewFilter; placeholder?: string }[] = [
  { key: "kind", placeholder: "cites" },
  { key: "method", placeholder: "rule:" },
  { key: "actor" },
  { key: "from_under_path", placeholder: "/board" },
  { key: "to_under_path" },
  { key: "from_document_id" },
  { key: "to_document_id" },
  { key: "judge_verdict", placeholder: "accept" },
  { key: "created_after", placeholder: "2026-10-01T00:00:00Z" },
  { key: "created_before" },
];

const labelKey = (k: keyof ReviewFilter) => `knowledge.review.filter.${k}`;

// The English words a chip shows for a filter the URL carries; a field without
// one (set by a link, not the form) shows its key. FilterChips translates them.
function chipLabel(k: keyof ReviewFilter): string {
  const m = (knowledgeReview as Record<string, unknown>)[labelKey(k)];
  return typeof m === "string" ? m : k;
}

export function FilterForm({
  filter,
  onApply,
}: {
  filter: ReviewFilter;
  onApply: (f: ReviewFilter) => void;
}) {
  const t = useKnowledgeT();
  const [draft, setDraft] = useState<ReviewFilter>(filter);
  const key = JSON.stringify(filter);
  useEffect(() => setDraft(filter), [key]); // eslint-disable-line react-hooks/exhaustive-deps
  return (
    <form
      className="review-filters"
      aria-label={t("knowledge.review.filters.form")}
      onSubmit={(e) => {
        e.preventDefault();
        onApply(draft);
      }}
    >
      {FILTER_FIELDS.map((fld) => (
        <label key={fld.key} className="review-filter">
          <span>{t.dynamic(labelKey(fld.key), chipLabel(fld.key))}</span>
          <input
            value={(draft[fld.key] as string | undefined) ?? ""}
            placeholder={fld.placeholder}
            onChange={(e) => setDraft({ ...draft, [fld.key]: e.target.value || undefined })}
          />
        </label>
      ))}
      <label className="review-filter">
        <span>{t("knowledge.review.filter.min_confidence")}</span>
        <input
          type="number"
          min={0}
          max={1}
          step={0.05}
          value={draft.min_confidence ?? ""}
          onChange={(e) =>
            setDraft({ ...draft, min_confidence: e.target.value === "" ? undefined : Number(e.target.value) })
          }
        />
      </label>
      <label className="review-filter">
        <span>{t("knowledge.review.filter.has_judge_verdict")}</span>
        <select
          value={draft.has_judge_verdict === undefined ? "" : String(draft.has_judge_verdict)}
          onChange={(e) =>
            setDraft({ ...draft, has_judge_verdict: e.target.value === "" ? undefined : e.target.value === "true" })
          }
        >
          <option value="">{t("knowledge.review.filters.any")}</option>
          <option value="true">{t("knowledge.review.filters.judged")}</option>
          <option value="false">{t("knowledge.review.filters.notJudged")}</option>
        </select>
      </label>
      <label className="review-filter">
        <span>{t("knowledge.review.filter.judge_audit")}</span>
        <select
          value={draft.judge_audit ?? ""}
          onChange={(e) => {
            const v = e.target.value;
            if (v === "pending" || v === "confirmed" || v === "overturned") setDraft({ ...draft, ...auditFilter(v) });
            else setDraft({ ...draft, judge_audit: undefined, status: undefined });
          }}
        >
          <option value="">{t("knowledge.review.filters.any")}</option>
          <option value="pending">{t("knowledge.review.filters.awaitingAudit")}</option>
          <option value="confirmed">{t("knowledge.review.filters.confirmed")}</option>
          <option value="overturned">{t("knowledge.review.filters.overturned")}</option>
        </select>
      </label>
      <div className="review-filter-buttons">
        <button type="submit" className="console-btn">
          {t("knowledge.review.filters.apply")}
        </button>
        <button type="button" className="console-btn" onClick={() => onApply({})}>
          {t("knowledge.review.filters.clear")}
        </button>
      </div>
    </form>
  );
}

// activeFilters lists the filters a URL carries, one chip each.
export function activeFilters(f: ReviewFilter): { key: keyof ReviewFilter; label: string; value: string }[] {
  const out: { key: keyof ReviewFilter; label: string; value: string }[] = [];
  for (const [k, v] of Object.entries(f) as [keyof ReviewFilter, unknown][]) {
    if (v === undefined || v === "" || (Array.isArray(v) && v.length === 0)) continue;
    // The audit filter sets the status it needs; one chip says both.
    if (k === "status" && f.judge_audit) continue;
    out.push({ key: k, label: chipLabel(k), value: Array.isArray(v) ? v.join(", ") : String(v) });
  }
  return out;
}

// withoutFilter is the filter with one chip removed — and, for the audit filter,
// the status it brought with it.
export function withoutFilter(f: ReviewFilter, key: keyof ReviewFilter): ReviewFilter {
  const out: ReviewFilter = { ...f };
  delete out[key];
  if (key === "judge_audit") delete out.status;
  return out;
}

export function FilterChips({ filter, onApply }: { filter: ReviewFilter; onApply: (f: ReviewFilter) => void }) {
  const t = useKnowledgeT();
  const chips = activeFilters(filter);
  if (chips.length === 0) return null;
  return (
    <div className="review-chips" aria-label={t("knowledge.review.filters.chips")}>
      {chips.map((c) => {
        const label = t.dynamic(labelKey(c.key), c.label);
        return (
          <span key={c.key} className="review-chip">
            <span className="review-chip-label">{label}:</span> {c.value}
            <button
              type="button"
              aria-label={t("knowledge.review.filters.remove", { label })}
              title={t("knowledge.review.filters.remove", { label })}
              onClick={() => onApply(withoutFilter(filter, c.key))}
            >
              ×
            </button>
          </span>
        );
      })}
    </div>
  );
}
