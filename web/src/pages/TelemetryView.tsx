import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from "react";
import {
  deleteTelemetry,
  getTelemetry,
  putTelemetry,
  testTelemetry,
  type TelemetryPolicy,
  type TelemetryPolicyInput,
  type TelemetryResult,
  type TelemetryStatus,
  type TelemetryTest,
} from "../api";
import { ApiError } from "../lib/apiError";
import { usePrincipal } from "../components/Layout";
import ErrorNotice from "../components/ErrorNotice";
import TenantCombobox from "../components/TenantCombobox";
import { DetailHeader, MetaGrid } from "../components/console/parts";

// TelemetryView — a tenant's own telemetry export: where the tenant's spans and
// its own metric series go beside the operator's. An admin manages any tenant (picked
// in the title line, like the Limits page's focus); a tenant operator its own. A tenant
// has at most one policy, so the page is one console pane: the policy's breadcrumb
// with its actions, its state, then the form's sections and the export status. The server holds every rule — the page only
// catches an empty endpoint and an out-of-range ratio, so the rule and its
// wording stay in one place and a refusal shows the server's own sentence.

const PROTOCOLS = ["http/protobuf", "grpc"] as const;
const SIGNALS = ["traces", "metrics"] as const;

// isTelemetryDisabled is the operator's gate being off: every route answers
// 404 feature_disabled then, which is a state of the deployment, not an error.
export function isTelemetryDisabled(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404 && e.code === "feature_disabled";
}

// parseRatio reads the sampler ratio box: "" means the server's default, a
// number in [0, 1] is sent, anything else is refused before the round trip.
export function parseRatio(text: string): number | undefined | null {
  const t = text.trim();
  if (t === "") return undefined;
  const n = Number(t);
  return Number.isFinite(n) && n >= 0 && n <= 1 ? n : null;
}

// parseMaxChars reads the content length box: "" means the server's default, a
// whole number from 256 to 65536 is sent, anything else is refused.
export function parseMaxChars(text: string): number | undefined | null {
  const t = text.trim();
  if (t === "") return undefined;
  const n = Number(t);
  return Number.isInteger(n) && n >= 256 && n <= 65536 ? n : null;
}

export default function TelemetryView() {
  const principal = usePrincipal();
  // A null principal is open mode, which is admin-equivalent.
  const isAdmin = !principal || principal.is_admin;
  const [tenant, setTenant] = useState("");
  const [result, setResult] = useState<TelemetryResult | null>(null);
  const [disabled, setDisabled] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [flash, setFlash] = useState("");
  const [busy, setBusy] = useState(false);

  // run wraps every call the same way: the disabled gate is a page state, any
  // other refusal is shown, and a call's result replaces the page's view.
  const run = useCallback(async (call: () => Promise<TelemetryResult>, done?: string) => {
    setBusy(true);
    setFlash("");
    try {
      const res = await call();
      setResult(res);
      setDisabled(false);
      setErr(null);
      if (done) setFlash(done);
    } catch (e) {
      if (isTelemetryDisabled(e)) {
        setDisabled(true);
        setResult(null);
        setErr(null);
      } else {
        setErr(e);
      }
    } finally {
      setBusy(false);
    }
  }, []);

  const load = useCallback((t: string) => run(() => getTelemetry(t.trim() || undefined)), [run]);

  useEffect(() => {
    void load("");
    // Once on mount; later loads follow the tenant field's Load and picks, so a
    // half-typed tenant id does not query the endpoint per keystroke.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  if (disabled) return <TelemetryDisabled />;

  // Writes address the tenant the page shows, so a tenant typed but not yet
  // loaded cannot receive a policy written while another tenant's is on screen.
  const shown = result?.tenant || undefined;
  const policy = result?.policy ?? null;

  return (
    <div className="console-page telemetry-view">
      <div className="console-title">
        <h2>Telemetry</h2>
        <span className="settings-muted">this tenant&rsquo;s traces and metrics, to a collector of yours</span>
        {isAdmin && (
          <span className="telemetry-tenant">
            <label>
              tenant
              <TenantCombobox
                value={tenant}
                onChange={setTenant}
                onPick={(t) => {
                  setTenant(t);
                  void load(t);
                }}
                enabled={isAdmin}
                placeholder="tenant id"
              />
            </label>
            <button type="button" className="console-btn" onClick={() => void load(tenant)} disabled={busy}>
              {busy ? "Loading…" : "Load"}
            </button>
          </span>
        )}
      </div>
      <ErrorNotice error={err} />
      {flash && <div className="settings-flash">{flash}</div>}
      <div className="console-pane">
        {result ? (
          <TelemetryForm
            // Remount on a new stored policy so the draft starts from it.
            key={`${result.tenant}|${policy?.updated_at ?? ""}|${policy ? "p" : "-"}`}
            tenant={result.tenant}
            policy={policy}
            status={result.status}
            test={result.test}
            busy={busy}
            onSave={(input) => run(() => putTelemetry(input, shown), "policy saved")}
            onRemove={() => {
              if (!window.confirm(`Stop exporting tenant "${result.tenant}"'s traces and remove its telemetry policy?`)) {
                return;
              }
              void run(() => deleteTelemetry(shown), "policy removed");
            }}
            onTest={() => run(() => testTelemetry(shown))}
          />
        ) : (
          <div className="console-detail">
            <DetailHeader crumbs={[{ label: "Telemetry" }]} />
            <div className="console-detail-body">
              <TelemetryAbout />
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function TelemetryAbout() {
  return (
    <p className="settings-help">
      Send this tenant&rsquo;s own traces and metrics to an OpenTelemetry collector of yours, beside the
      operator&rsquo;s. Only the tenant&rsquo;s spans are sent, with a minimal resource and no error text; runs that
      keep no trace are never sent. Metrics are the tenant&rsquo;s own series, pushed every minute.
    </p>
  );
}

export function TelemetryDisabled() {
  return (
    <div className="console-page telemetry-view">
      <div className="console-title">
        <h2>Telemetry</h2>
      </div>
      <div className="console-pane">
        <div className="console-detail">
          <DetailHeader crumbs={[{ label: "Telemetry" }]} />
          <div className="console-detail-body">
            <p className="settings-help">
              Tenant telemetry export is not enabled on this deployment (the operator sets{" "}
              <code>LOOMCYCLE_TENANT_TELEMETRY=1</code>).
            </p>
          </div>
        </div>
      </div>
    </div>
  );
}

// Field is one row of the form: its name in the label column, the control and the
// rule beneath it in the other.
function Field({ name, help, children }: { name: string; help?: ReactNode; children: ReactNode }) {
  return (
    <label className="telemetry-field">
      <span className="telemetry-field-name">{name}</span>
      <span className="telemetry-field-body">
        {children}
        {help && <span className="settings-muted">{help}</span>}
      </span>
    </label>
  );
}

export function TelemetryForm({
  tenant,
  policy,
  status,
  test,
  busy,
  onSave,
  onRemove,
  onTest,
}: {
  tenant: string;
  policy: TelemetryPolicy | null;
  status?: TelemetryStatus;
  test?: TelemetryTest;
  busy: boolean;
  onSave: (input: TelemetryPolicyInput) => Promise<void> | void;
  onRemove: () => void;
  onTest: () => Promise<void> | void;
}) {
  const [endpoint, setEndpoint] = useState(policy?.endpoint ?? "");
  const [protocol, setProtocol] = useState(policy?.protocol || PROTOCOLS[0]);
  const [credential, setCredential] = useState(policy?.headers_credential ?? "");
  const [ratio, setRatio] = useState(policy ? String(policy.sampler_ratio) : "");
  // A stored policy names its signals; a new one starts at the server's
  // default, traces.
  const [signals, setSignals] = useState<string[]>(policy?.signals?.length ? policy.signals : ["traces"]);
  const [capture, setCapture] = useState(policy?.content_capture === "on");
  const [maxChars, setMaxChars] = useState(
    policy?.content_capture === "on" && policy.content_max_chars ? String(policy.content_max_chars) : "",
  );
  const [err, setErr] = useState("");

  const submit = (e: FormEvent) => {
    e.preventDefault();
    const r = parseRatio(ratio);
    if (!endpoint.trim()) {
      setErr("endpoint is required: the OTLP base URL of your collector");
      return;
    }
    if (r === null) {
      setErr("sampler ratio must be a number from 0 to 1");
      return;
    }
    // None ticked would reach the server as its default, traces: not what the
    // boxes said.
    const picked = SIGNALS.filter((s) => signals.includes(s));
    if (picked.length === 0) {
      setErr("pick traces, metrics or both");
      return;
    }
    const m = capture ? parseMaxChars(maxChars) : undefined;
    if (m === null) {
      setErr("content length must be a whole number from 256 to 65536");
      return;
    }
    setErr("");
    const input: TelemetryPolicyInput = { endpoint: endpoint.trim(), protocol, signals: picked };
    if (credential.trim()) input.headers_credential = credential.trim();
    if (r !== undefined) input.sampler_ratio = r;
    if (capture) {
      input.content_capture = "on";
      if (m !== undefined) input.content_max_chars = m;
    }
    void onSave(input);
  };

  return (
    <form className="console-detail telemetry-form" onSubmit={submit}>
      <DetailHeader
        crumbs={[{ label: "Telemetry" }, { label: tenant || "(no tenant)" }]}
        actions={
          <>
            <button type="button" onClick={() => void onTest()} disabled={busy || !policy} title="Send one test span to the saved collector">
              Send test
            </button>
            <button type="button" className="danger" onClick={onRemove} disabled={busy || !policy} title="Stop exporting and remove the policy">
              Remove
            </button>
            <button type="submit" className="console-btn console-primary" disabled={busy}>
              Save
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [
              "state",
              !policy
                ? "no policy: nothing is sent"
                : status?.exporting
                  ? `exporting ${(policy.signals?.length ? policy.signals : ["traces"]).join(" and ")}`
                  : "saved, not exporting on this replica",
            ],
            [
              "saved",
              policy?.updated_at ? (
                <span key="s">
                  <time dateTime={policy.updated_at}>{policy.updated_at}</time>
                  {policy.updated_by && <> by {policy.updated_by}</>}
                </span>
              ) : null,
            ],
          ]}
        />
        {test && <TelemetryTestOutcome test={test} />}
        {!policy && <TelemetryAbout />}

        <div className="console-section-label">destination</div>
        <div className="telemetry-fields">
          <Field
            name="endpoint"
            help={
              <>
                The collector&rsquo;s OTLP base URL. It must be https unless the operator allows http for a lab; a grpc
                endpoint is a host and port with no path.
              </>
            }
          >
            <input
              name="endpoint"
              type="text"
              inputMode="url"
              value={endpoint}
              placeholder="https://otel.example.com:4318"
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setEndpoint(e.target.value)}
            />
          </Field>
          <Field name="protocol">
            <select name="protocol" value={protocol} onChange={(e) => setProtocol(e.target.value)}>
              {PROTOCOLS.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </select>
          </Field>
          <Field
            name="headers credential"
            help={
              <>
                The name of a tenant credential (tenant credentials page) whose value is a header block,{" "}
                <code>name=value,name=value</code> — for example <code>authorization=Basic …,x-scope-orgid=…</code>.
                Its allowed URLs must restrict it to this endpoint.
              </>
            }
          >
            <input
              name="headers_credential"
              value={credential}
              placeholder="(none)"
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setCredential(e.target.value)}
            />
          </Field>
          <Field name="sampler ratio" help="The share of traces sent, 0 to 1. Empty means 1; the operator may cap it lower.">
            <input
              name="sampler_ratio"
              type="number"
              min={0}
              max={1}
              // "any": a stored ratio such as 0.333 is valid, and a fixed step would
              // have the browser refuse to submit it.
              step="any"
              value={ratio}
              placeholder="1"
              onChange={(e) => setRatio(e.target.value)}
            />
          </Field>
        </div>

        <div className="console-section-label">signals</div>
        <div className="telemetry-fields">
          <div className="telemetry-field">
            <span className="telemetry-field-name">send</span>
            <span className="telemetry-field-body">
              <span className="telemetry-checks">
                {SIGNALS.map((s) => (
                  <label key={s}>
                    <input
                      type="checkbox"
                      name={`signal_${s}`}
                      checked={signals.includes(s)}
                      onChange={(e) =>
                        setSignals((cur) => (e.target.checked ? [...cur.filter((x) => x !== s), s] : cur.filter((x) => x !== s)))
                      }
                    />{" "}
                    {s}
                  </label>
                ))}
              </span>
              <span className="settings-muted">
                Metrics are this tenant&rsquo;s own series (runs, tokens, model and tool calls), pushed every minute.
              </span>
            </span>
          </div>
        </div>

        <div className="console-section-label">content</div>
        <div className="telemetry-fields">
          <div className="telemetry-field">
            <span className="telemetry-field-name">capture</span>
            <span className="telemetry-field-body">
              <span className="telemetry-checks">
                <label>
                  <input name="content_capture" type="checkbox" checked={capture} onChange={(e) => setCapture(e.target.checked)} />{" "}
                  capture content
                </label>
              </span>
              <span className="settings-muted">
                Also send what each run&rsquo;s model was given and answered, and what its tools were called with and
                returned, with secrets masked. Only where the operator allows it; agents that opt out and runs that keep
                no trace never send it.
              </span>
            </span>
          </div>
          {capture && (
            <>
              <Field name="content length" help="Each captured field is cut to this many characters. Empty means 4096.">
                <input
                  name="content_max_chars"
                  type="number"
                  min={256}
                  max={65536}
                  step={1}
                  value={maxChars}
                  placeholder="4096"
                  onChange={(e) => setMaxChars(e.target.value)}
                />
              </Field>
              <div className="settings-warning telemetry-wide" role="note">
                Content sent to your collector is outside loomcycle&rsquo;s erasure: erasing a person here cannot remove
                what was already sent there. An erasure report names the time span in which content was sent.
              </div>
            </>
          )}
        </div>
        {err && <div className="settings-error">{err}</div>}

        {status && <TelemetryStatusBlock status={status} />}
      </div>
    </form>
  );
}

// TelemetryTestOutcome shows the server's error text verbatim: it is already
// the part that is the tenant's to read (the collector's answer, a refused
// credential), and paraphrasing it would lose the detail that fixes it.
export function TelemetryTestOutcome({ test }: { test: TelemetryTest }) {
  return test.ok ? (
    <div className="settings-flash" role="status">
      test delivered in {test.duration_ms} ms
    </div>
  ) : (
    <div className="settings-error" role="alert">
      test failed after {test.duration_ms} ms: {test.error || "no reason given"}
    </div>
  );
}

// TelemetryStatusBlock is the export as the answering replica sees it. Each
// replica exports on its own, so the counts are that replica's alone.
export function TelemetryStatusBlock({ status }: { status: TelemetryStatus }) {
  return (
    <>
      <div className="console-section-label" title="Each replica exports on its own, so these counts are this replica's alone">
        export status{status.replica ? ` · replica ${status.replica}` : ""}
      </div>
      <MetaGrid
        rows={[
          ["exporting", status.exporting ? "yes" : "no"],
          ["exported spans", String(status.exported_spans)],
          ["dropped spans", String(status.dropped_spans)],
          ["export failures", String(status.export_failures)],
          [
            "last success",
            status.last_success_at ? (
              <time key="ok" className="telemetry-time" dateTime={status.last_success_at}>
                {status.last_success_at}
              </time>
            ) : (
              "—"
            ),
          ],
        ]}
      />
      {status.last_error && (
        <div className="settings-error">
          last error
          {status.last_error_at && (
            <>
              {" "}
              at <time dateTime={status.last_error_at}>{status.last_error_at}</time>
            </>
          )}
          : {status.last_error}
        </div>
      )}
    </>
  );
}
