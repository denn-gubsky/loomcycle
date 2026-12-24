import { useEffect, useRef, useState } from "react";
import {
  type ModelConfigPriceInput,
  type ModelConfigTarget,
  type ModelConfigTest,
  type ModelConfigView,
  testModelConfigModel,
} from "../../api";
import Combobox from "../../components/Combobox";
import ErrorNotice from "../../components/ErrorNotice";
import { useFormat } from "@loomcycle/i18n";
import { useCostT } from "../../i18n/cost";
import { type Candidate, type DraftProvider, expand, moved } from "./draft";

// The inputs the routing page's panes share.

const ALIAS = "\u0000alias"; // no provider id can be this

/** A provider's model list, read once in a while (ModelConfigPage): the server
 *  asks the provider for it, and only so often. */
export type ModelLists = (provider: string) => Promise<string[]>;

/** Picks one model: a provider and then a model from its live list (or typed),
 *  or an alias. */
export function ModelPicker({
  models: listOf,
  providers,
  view,
  withAlias,
  submit,
  onPick,
}: {
  models: ModelLists;
  providers: DraftProvider[];
  view: ModelConfigView;
  withAlias: boolean;
  submit: string;
  onPick: (c: Candidate) => void;
}) {
  const t = useCostT();
  const [provider, setProvider] = useState(withAlias ? ALIAS : "");
  const [model, setModel] = useState("");
  // null while the list is on its way or could not be had: typing still works.
  const [models, setModels] = useState<string[] | null>(null);
  const [note, setNote] = useState("");

  useEffect(() => {
    setModels(null);
    setNote("");
    if (!provider || provider === ALIAS) return;
    let gone = false;
    listOf(provider).then(
      (r) => !gone && setModels(r),
      (e: unknown) => !gone && setNote(e instanceof Error ? e.message : String(e)),
    );
    return () => {
      gone = true;
    };
  }, [provider, listOf]);

  const aliases = Object.keys(view.models)
    .filter((n) => (view.models[n]!.kind ?? "chat") === "chat" && view.models[n]!.provider)
    .sort();
  const names = provider === ALIAS ? aliases : models;
  const ready = provider !== "" && model.trim() !== "" && (provider !== ALIAS || aliases.includes(model.trim()));

  return (
    <form
      className="routing-picker"
      onSubmit={(e) => {
        e.preventDefault();
        if (!ready) return;
        const name = model.trim();
        onPick(provider === ALIAS ? expand(view, name) : { provider, model: name });
        setModel("");
      }}
    >
      <select
        aria-label={t("cost.routing.edit.provider")}
        value={provider}
        onChange={(e) => {
          setProvider(e.target.value);
          setModel("");
        }}
      >
        {withAlias ? <option value={ALIAS}>{t("cost.routing.edit.anAlias")}</option> : <option value="">{t("cost.routing.edit.chooseProvider")}</option>}
        {providers.map((p) => (
          <option key={p.id} value={p.id} disabled={!!p.refused} title={p.refused}>
            {p.id}
          </option>
        ))}
      </select>
      <Combobox
        value={model}
        onChange={setModel}
        onPick={setModel}
        rows={
          names
            ? (q) =>
                names
                  .filter((n) => n.toLowerCase().includes(q.trim().toLowerCase()))
                  .slice(0, 100)
                  .map((n) => ({ id: n, label: n, hint: provider === ALIAS ? view.models[n]?.provider : undefined }))
            : null
        }
        placeholder={provider === ALIAS ? t("cost.routing.edit.aliasName") : t("cost.routing.edit.modelName")}
        listLabel={t("cost.routing.edit.modelList")}
        toggleLabel={t("cost.routing.edit.showModels")}
      />
      <button type="submit" className="console-btn" disabled={!ready}>
        {submit}
      </button>
      {note && <p className="settings-help routing-picker-note">{t("cost.routing.edit.noList", { error: note })}</p>}
    </form>
  );
}

/** A number box that keeps what is typed ("0.") while it is not yet a number.
 *  undefined is an empty box. */
export function NumberField({
  label,
  value,
  placeholder,
  integer,
  disabled,
  onChange,
}: {
  label: string;
  value: number | undefined;
  placeholder?: string;
  integer?: boolean;
  disabled?: boolean;
  onChange: (v: number | undefined) => void;
}) {
  const t = useCostT();
  const box = useRef<HTMLInputElement>(null);
  const parse = (s: string): number | undefined | null => {
    if (s.trim() === "") return undefined;
    // "1,250" is a thousand to one reader and one and a quarter to another.
    if (/^[1-9]\d{0,2},\d{3}$/.test(s.trim())) return null;
    const n = Number(s.trim().replace(",", "."));
    return Number.isFinite(n) && n >= 0 && (!integer || Number.isInteger(n)) ? n : null;
  };
  const [text, setText] = useState(value === undefined ? "" : String(value));
  const shown = parse(text);
  const invalid = shown === null;
  useEffect(() => {
    // Save asks the page's boxes whether they are valid (ModelConfigPage).
    box.current?.setCustomValidity(invalid ? t(integer ? "cost.routing.edit.badWhole" : "cost.routing.edit.badNumber") : "");
  }, [invalid, integer, t]);
  const follow = () => setText((cur) => (parse(cur) === value ? cur : value === undefined ? "" : String(value)));
  useEffect(() => {
    // The value changed from outside: a reset, or another entry. Not while it is
    // being typed: an emptied box would fill with the inherited value at once.
    if (document.activeElement !== box.current) follow();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value]);
  return (
    <label className="routing-number">
      <span>{label}</span>
      <input
        ref={box}
        type="text"
        inputMode={integer ? "numeric" : "decimal"}
        value={text}
        placeholder={placeholder}
        disabled={disabled}
        aria-invalid={invalid}
        onBlur={() => !invalid && follow()}
        onChange={(e) => {
          setText(e.target.value);
          const v = parse(e.target.value);
          if (v !== null) onChange(v);
        }}
      />
    </label>
  );
}

/** What a model other than a chat one is for. */
export type Service = "audio" | "media";

/** What each is billed by: a speech model by its tokens, the minute or the
 *  character, one that makes media by its tokens, the file or the minute. */
const PRICE_FIELDS = {
  chat: ["input", "output", "cache_read", "cache_write"],
  audio: ["input", "output", "per_minute", "per_million_chars"],
  media: ["per_piece", "per_minute", "input", "output", "image_input", "image_output"],
} as const;
/** The prices the folded line can show instead of the tokens', first one set. */
const UNIT_PRICES = { chat: [], audio: ["per_minute", "per_million_chars"], media: ["per_piece", "per_minute"] } as const;
const UNIT_TEXT = { per_minute: "cost.routing.edit.pricePerMinute", per_million_chars: "cost.routing.edit.pricePerChars", per_piece: "cost.routing.edit.pricePerPiece" } as const;

/** A model's price, folded. Editing one field writes the whole price, because a
 *  layer replaces a price whole. */
export function PriceRow({
  pair,
  view,
  own,
  canEdit,
  service,
  onChange,
}: {
  /** provider/model. */
  pair: string;
  view: ModelConfigView;
  /** This layer sets the price. */
  own: boolean;
  canEdit: boolean;
  service?: Service;
  onChange: (p: ModelConfigPriceInput | null) => void;
}) {
  const t = useCostT();
  const f = useFormat();
  const price = view.pricing.models[pair];
  const currency = price?.currency || view.pricing.currency || "";
  const money = (n: number | undefined) => f.number(n ?? 0, { maximumFractionDigits: 4 });
  const unit = UNIT_PRICES[service ?? "chat"].find((k) => price?.[k]);
  return (
    <details className="routing-price">
      <summary>
        {price && unit
          ? t(UNIT_TEXT[unit], { price: money(price[unit]), currency })
          : price
          ? t("cost.routing.edit.price", { input: money(price.input), output: money(price.output), currency })
          : t("cost.routing.edit.noPrice")}
      </summary>
      <div className="routing-price-fields">
        {PRICE_FIELDS[service ?? "chat"].map((k) => (
          <NumberField
            key={k}
            label={t(`cost.routing.edit.price.${k}`)}
            value={price?.[k]}
            disabled={!canEdit}
            onChange={(v) => {
              const next: ModelConfigPriceInput = {};
              for (const [name, x] of Object.entries(price ?? {})) if (name !== "source") Object.assign(next, { [name]: x });
              if (v === undefined) delete next[k];
              else next[k] = v;
              // Named, because the copied numbers are in it whatever currency
              // this layer's own prices are in.
              if (currency) next.currency = currency;
              // A price of nothing is a price of zero, which counts calls as free.
              onChange(Object.keys(next).some((name) => name !== "currency") ? next : null);
            }}
          />
        ))}
        {own && canEdit && (
          <button type="button" className="console-btn" onClick={() => onChange(null)}>
            {t("cost.routing.edit.reset")}
          </button>
        )}
      </div>
    </details>
  );
}

/** One real, charged call to a model, and what came back. */
export function TryModel({ target, c }: { target: ModelConfigTarget; c: Candidate }) {
  const t = useCostT();
  const f = useFormat();
  const [busy, setBusy] = useState(false);
  const [res, setRes] = useState<ModelConfigTest | null>(null);
  const [err, setErr] = useState<unknown>(null);
  const run = async () => {
    setBusy(true);
    setErr(null);
    setRes(null);
    try {
      // The pair rather than the alias where there is one: an alias that is
      // still being edited is not stored yet.
      const r = c.provider && c.model ? await testModelConfigModel(target, c.provider, c.model) : await testModelConfigModel(target, "", c.alias ?? "");
      setRes(r.test ?? null);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="routing-try">
      <button type="button" className="console-btn" onClick={() => void run()} disabled={busy} title={t("cost.routing.edit.tryTitle")}>
        {busy ? t("cost.routing.edit.trying") : t("cost.routing.edit.try")}
      </button>
      <span role="status">
        {res &&
          (res.ok ? (
            <>
              <q>{res.answer}</q>{" "}
              <span className="settings-muted">
                {t("cost.routing.edit.tryResult", {
                  seconds: f.number(res.duration_ms / 1000, { maximumFractionDigits: 1 }),
                  tokens: f.number((res.input_tokens ?? 0) + (res.output_tokens ?? 0)),
                })}
                {" · "}
                {res.cost === undefined
                  ? t("cost.routing.edit.noPrice")
                  : `${f.number(res.cost, { maximumFractionDigits: 6 })} ${res.currency ?? ""}`}
              </span>
            </>
          ) : (
            <span className="routing-problem">{res.error}</span>
          ))}
      </span>
      <ErrorNotice error={err} />
    </div>
  );
}

/** An ordered list of names that can be reordered, cut and added to. */
export function OrderEditor({ items, all, canEdit, onChange }: { items: string[]; all: string[]; canEdit: boolean; onChange: (v: string[]) => void }) {
  const t = useCostT();
  const left = all.filter((x) => !items.includes(x));
  return (
    <div>
      <ol className="routing-order">
        {items.map((x, i) => (
          <li key={x}>
            <code>{x}</code>
            {canEdit && (
              <RowButtons
                name={x}
                first={i === 0}
                last={i === items.length - 1}
                onMove={(d) => onChange(moved(items, i, i + d))}
                // The last one stays: an empty order is refused, and "reset" is how
                // to have none.
                onRemove={items.length > 1 ? () => onChange(items.filter((y) => y !== x)) : undefined}
              />
            )}
          </li>
        ))}
      </ol>
      {canEdit && left.length > 0 && (
        <select aria-label={t("cost.routing.edit.addProvider")} value="" onChange={(e) => e.target.value && onChange([...items, e.target.value])}>
          <option value="">{t("cost.routing.edit.addProvider")}</option>
          {left.map((x) => (
            <option key={x} value={x}>
              {x}
            </option>
          ))}
        </select>
      )}
    </div>
  );
}

export function RowButtons({
  name,
  first,
  last,
  onMove,
  onRemove,
}: {
  name: string;
  first: boolean;
  last: boolean;
  onMove: (by: -1 | 1) => void;
  onRemove?: () => void;
}) {
  const t = useCostT();
  return (
    <span className="routing-row-buttons">
      {/* Not `disabled` at the end of the list: that would drop the keyboard's
          place on the entry just moved there. */}
      {([-1, 1] as const).map((by) => {
        const end = by < 0 ? first : last;
        const label = by < 0 ? t("cost.routing.edit.moveUp", { name }) : t("cost.routing.edit.moveDown", { name });
        return (
          <button key={by} type="button" className="console-btn console-icon-btn" aria-disabled={end} onClick={() => !end && onMove(by)} aria-label={label} title={label}>
            {by < 0 ? "↑" : "↓"}
          </button>
        );
      })}
      {onRemove && (
        <button type="button" className="console-btn console-icon-btn" onClick={onRemove} aria-label={t("cost.routing.edit.remove", { name })} title={t("cost.routing.edit.remove", { name })}>
          ×
        </button>
      )}
    </span>
  );
}
