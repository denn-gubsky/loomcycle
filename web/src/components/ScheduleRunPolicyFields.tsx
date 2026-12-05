// The two fields that say what a schedule does when its runs overlap or its
// slots are missed: concurrency_policy and catch_up_max. Shared by the create
// and fork forms. Blank = omit from the overlay — the default on create,
// the parent's value on fork — so a form never sends a value the operator
// did not choose.
import { useAgentsT } from "../i18n/agents";

export const CATCH_UP_MAX_LIMIT = 1000;

interface Props {
  policy: string;
  onPolicy: (v: string) => void;
  catchUpMax: string;
  onCatchUpMax: (v: string) => void;
  // inherit labels the blank choice for a fork ("inherit") vs a create
  // ("default: forbid").
  inherit?: boolean;
}

export default function ScheduleRunPolicyFields({ policy, onPolicy, catchUpMax, onCatchUpMax, inherit }: Props) {
  const t = useAgentsT();
  return (
    <>
      <label className="modal-field">
        <span>{t("agents.scheduleForm.optional", { field: "concurrency_policy" })}</span>
        <select value={policy} onChange={(e) => onPolicy(e.target.value)}>
          <option value="">{inherit ? t("agents.policy.inherit") : t("agents.policy.default")}</option>
          <option value="forbid">{t("agents.policy.forbid")}</option>
          <option value="allow">{t("agents.policy.allow")}</option>
          <option value="replace">{t("agents.policy.replace")}</option>
        </select>
      </label>
      <label className="modal-field">
        <span>{t("agents.scheduleForm.optional", { field: "catch_up_max" })}</span>
        <input
          type="number"
          min="0"
          max={CATCH_UP_MAX_LIMIT}
          value={catchUpMax}
          onChange={(e) => onCatchUpMax(e.target.value)}
          placeholder={inherit ? t("agents.policy.catchUpInherit") : t("agents.policy.catchUpPlaceholder")}
        />
      </label>
    </>
  );
}

// applyRunPolicy writes the chosen values into a create/fork overlay. Returns
// an error message for a value the server would refuse, else null; invalid
// words it in the page's language (English by default).
export function applyRunPolicy(
  overlay: Record<string, unknown>,
  policy: string,
  catchUpMax: string,
  invalid: (max: number) => string = (max) => `catch_up_max must be an integer from 0 to ${max}.`,
): string | null {
  if (policy) overlay.concurrency_policy = policy;
  if (catchUpMax.trim()) {
    const n = Number(catchUpMax.trim());
    if (!Number.isInteger(n) || n < 0 || n > CATCH_UP_MAX_LIMIT) {
      return invalid(CATCH_UP_MAX_LIMIT);
    }
    overlay.catch_up_max = n;
  }
  return null;
}
