import { useState } from "react";

// ConfirmButton is the two-step confirm the run detail panes use (see
// DraftPanel's discard): the first click asks, the second acts.
export function ConfirmButton({
  label,
  confirmLabel,
  keepLabel,
  onConfirm,
  disabled,
}: {
  label: string;
  confirmLabel: string;
  keepLabel: string;
  onConfirm: () => Promise<void>;
  disabled?: boolean;
}) {
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  if (!asking) {
    return (
      <button type="button" className="cancel-btn" disabled={disabled} onClick={() => setAsking(true)}>
        {label}
      </button>
    );
  }
  return (
    <span className="team-walk-confirm">
      <button
        type="button"
        className="cancel-btn"
        disabled={busy || disabled}
        onClick={async () => {
          setBusy(true);
          setErr(null);
          try {
            await onConfirm();
            setAsking(false);
          } catch (e) {
            setErr(e instanceof Error ? e.message : String(e));
          } finally {
            setBusy(false);
          }
        }}
      >
        {busy ? "…" : confirmLabel}
      </button>
      <button type="button" disabled={busy} onClick={() => setAsking(false)}>
        {keepLabel}
      </button>
      {err && <span className="err">{err}</span>}
    </span>
  );
}
