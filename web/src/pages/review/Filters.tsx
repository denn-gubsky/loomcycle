import { useEffect, useState } from "react";
import type { ReviewFilter } from "../../api";
import { auditFilter } from "../../lib/review";

// The queue's server filters: the full form, folded under the toolbar until asked
// for, and the active filters as chips that stay in view while the form is folded —
// so the list is never pushed down by thirteen fields to know what it shows.

const FILTER_FIELDS: { key: keyof ReviewFilter; label: string; placeholder?: string }[] = [
  { key: "kind", label: "kind", placeholder: "cites" },
  { key: "method", label: "method (prefix)", placeholder: "rule:" },
  { key: "actor", label: "actor" },
  { key: "from_under_path", label: "from under path", placeholder: "/board" },
  { key: "to_under_path", label: "to under path" },
  { key: "from_document_id", label: "from document" },
  { key: "to_document_id", label: "to document" },
  { key: "judge_verdict", label: "judge verdict", placeholder: "accept" },
  { key: "created_after", label: "created after", placeholder: "2026-10-01T00:00:00Z" },
  { key: "created_before", label: "created before" },
];

// The words a chip shows for a filter the URL carries; a field without one (set by
// a link, not the form) shows its key.
const CHIP_LABEL: Partial<Record<keyof ReviewFilter, string>> = {
  ...Object.fromEntries(FILTER_FIELDS.map((f) => [f.key, f.label])),
  min_confidence: "min confidence",
  has_judge_verdict: "judged",
  judge_audit: "judge audit",
  kinds: "kinds",
  from_unfiled: "from unfiled",
};

export function FilterForm({
  filter,
  onApply,
}: {
  filter: ReviewFilter;
  onApply: (f: ReviewFilter) => void;
}) {
  const [draft, setDraft] = useState<ReviewFilter>(filter);
  const key = JSON.stringify(filter);
  useEffect(() => setDraft(filter), [key]); // eslint-disable-line react-hooks/exhaustive-deps
  return (
    <form
      className="review-filters"
      aria-label="filters"
      onSubmit={(e) => {
        e.preventDefault();
        onApply(draft);
      }}
    >
      {FILTER_FIELDS.map((fld) => (
        <label key={fld.key} className="review-filter">
          <span>{fld.label}</span>
          <input
            value={(draft[fld.key] as string | undefined) ?? ""}
            placeholder={fld.placeholder}
            onChange={(e) => setDraft({ ...draft, [fld.key]: e.target.value || undefined })}
          />
        </label>
      ))}
      <label className="review-filter">
        <span>min confidence</span>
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
        <span>judged</span>
        <select
          value={draft.has_judge_verdict === undefined ? "" : String(draft.has_judge_verdict)}
          onChange={(e) =>
            setDraft({ ...draft, has_judge_verdict: e.target.value === "" ? undefined : e.target.value === "true" })
          }
        >
          <option value="">any</option>
          <option value="true">judged</option>
          <option value="false">not judged</option>
        </select>
      </label>
      <label className="review-filter">
        <span>judge audit</span>
        <select
          value={draft.judge_audit ?? ""}
          onChange={(e) => {
            const v = e.target.value;
            if (v === "pending" || v === "confirmed" || v === "overturned") setDraft({ ...draft, ...auditFilter(v) });
            else setDraft({ ...draft, judge_audit: undefined, status: undefined });
          }}
        >
          <option value="">any</option>
          <option value="pending">awaiting audit</option>
          <option value="confirmed">confirmed</option>
          <option value="overturned">overturned</option>
        </select>
      </label>
      <div className="review-filter-buttons">
        <button type="submit" className="console-btn">
          Apply
        </button>
        <button type="button" className="console-btn" onClick={() => onApply({})}>
          Clear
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
    out.push({ key: k, label: CHIP_LABEL[k] ?? k, value: Array.isArray(v) ? v.join(", ") : String(v) });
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
  const chips = activeFilters(filter);
  if (chips.length === 0) return null;
  return (
    <div className="review-chips" aria-label="active filters">
      {chips.map((c) => (
        <span key={c.key} className="review-chip">
          <span className="review-chip-label">{c.label}:</span> {c.value}
          <button
            type="button"
            aria-label={`Remove the ${c.label} filter`}
            title={`Remove the ${c.label} filter`}
            onClick={() => onApply(withoutFilter(filter, c.key))}
          >
            ×
          </button>
        </span>
      ))}
    </div>
  );
}
