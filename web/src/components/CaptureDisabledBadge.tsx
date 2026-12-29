// CaptureDisabledBadge explains why a schedule or webhook restored from a
// snapshot is disabled. A snapshot never carries literal user_credentials, so
// the restore writes a server-set capture_disabled marker listing the stripped
// keys; the def stays disabled — whatever its `enabled` says — until a fork
// re-supplies every one. A fork by someone who may not carry the literal values
// over writes the same marker. Without this the pane showed only "enabled: false"
// and nothing about how to fix it.

import { useRunsT } from "../i18n/runs";

// captureDisabledKeys reads the marker's keys off a def body. Empty when the
// def is not marked.
export function captureDisabledKeys(def: Record<string, unknown> | undefined | null): string[] {
  const marker = def?.capture_disabled;
  if (!marker || typeof marker !== "object") return [];
  const keys = (marker as { stripped_credentials?: unknown }).stripped_credentials;
  return Array.isArray(keys) ? keys.filter((k): k is string => typeof k === "string") : [];
}

export default function CaptureDisabledBadge({
  def,
}: {
  def: Record<string, unknown> | undefined | null;
}) {
  const t = useRunsT();
  const keys = captureDisabledKeys(def);
  if (keys.length === 0) return null;
  return (
    <div className="capture-disabled-badge" role="status">
      <strong>{t("runs.capture.disabled", { keys: keys.join(", ") })}</strong>
      <div className="capture-disabled-hint">{t("runs.capture.hint")}</div>
    </div>
  );
}
