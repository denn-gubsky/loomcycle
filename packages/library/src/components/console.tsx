import type { CSSProperties, KeyboardEvent, ReactNode } from "react";
import { useLibT } from "../i18n/text";

// The two-pane console parts the loomcycle Web UI draws its pages with — tree row,
// keyboard, detail header and meta grid — on the same global class names
// (.etree-*, .console-*), so the Library reads as one with those pages in the Web
// UI. The package's own styles.css carries scoped copies for an external host.

export function TreeItem({
  depth,
  expandable,
  expanded,
  onToggle,
  selected,
  onSelect,
  tabbable,
  name,
  title,
  marks,
  count,
  className,
  children,
}: {
  depth: number;
  expandable: boolean;
  expanded: boolean;
  onToggle: () => void;
  selected: boolean;
  onSelect: () => void;
  tabbable: boolean;
  name: ReactNode;
  title?: string;
  marks?: ReactNode;
  count?: ReactNode;
  className?: string;
  children?: ReactNode;
}) {
  const t = useLibT();
  const isOpen = expandable && expanded;
  return (
    <li
      className={`etree-node${className ? ` ${className}` : ""}`}
      role="treeitem"
      aria-level={depth + 1}
      aria-selected={selected}
      aria-expanded={expandable ? isOpen : undefined}
      tabIndex={tabbable ? 0 : -1}
    >
      <div className="etree-row" style={{ "--etree-depth": depth } as CSSProperties} title={title} onClick={onSelect}>
        <button
          type="button"
          className="etree-caret"
          tabIndex={-1}
          aria-label={t(isOpen ? "tree.collapse" : "tree.expand")}
          aria-expanded={expandable ? isOpen : undefined}
          disabled={!expandable}
          onClick={(e) => {
            e.stopPropagation();
            if (expandable) onToggle();
          }}
        >
          {expandable && (
            <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true" focusable="false">
              <path d="M3.5 2l3 3-3 3" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          )}
        </button>
        <span className="etree-icon" aria-hidden="true" />
        <span className="etree-name">{name}</span>
        {marks}
        {count}
      </div>
      {isOpen && children !== undefined && (
        <ul className="etree-children" role="group">
          {children}
        </ul>
      )}
    </li>
  );
}

// treeKeyDown: up / down move, right opens or steps in, left closes or steps out,
// Home / End jump, Enter / Space select, a letter jumps to the next row with it.
export function treeKeyDown(e: KeyboardEvent<HTMLElement>) {
  const item = e.target as HTMLElement;
  if (item.getAttribute("role") !== "treeitem" || !e.currentTarget.contains(item)) return;
  const items = Array.from(e.currentTarget.querySelectorAll<HTMLElement>('[role="treeitem"]'));
  const at = items.indexOf(item);
  const row = item.querySelector<HTMLElement>(":scope > .etree-row");
  const caret = row?.querySelector<HTMLButtonElement>(":scope > .etree-caret");
  const expanded = item.getAttribute("aria-expanded");
  const move = (to: HTMLElement | undefined | null) => to?.focus();
  switch (e.key) {
    case "ArrowDown":
      move(items[at + 1]);
      break;
    case "ArrowUp":
      move(items[at - 1]);
      break;
    case "Home":
      move(items[0]);
      break;
    case "End":
      move(items[items.length - 1]);
      break;
    case "ArrowRight":
      if (expanded === "false") caret?.click();
      else if (expanded === "true") move(item.querySelector<HTMLElement>(':scope > [role="group"] > [role="treeitem"]'));
      else return;
      break;
    case "ArrowLeft":
      if (expanded === "true") caret?.click();
      else move(item.parentElement?.closest<HTMLElement>('[role="treeitem"]'));
      break;
    case "Enter":
    case " ":
      row?.click();
      break;
    default: {
      if (e.key.length !== 1 || e.ctrlKey || e.metaKey || e.altKey) return;
      const ch = e.key.toLowerCase();
      const order = [...items.slice(at + 1), ...items.slice(0, at + 1)];
      move(order.find((el) => el.querySelector(":scope > .etree-row > .etree-name")?.textContent?.trim().toLowerCase().startsWith(ch)));
    }
  }
  e.preventDefault();
  e.stopPropagation();
}

export interface Crumb {
  label: string;
  title?: string;
  onClick?: () => void;
}

export function DetailHeader({ crumbs, actions }: { crumbs: Crumb[]; actions?: ReactNode }) {
  const t = useLibT();
  return (
    <div className="console-detail-header">
      <nav className="console-crumbs" aria-label={t("tree.breadcrumb")}>
        <ol>
          {crumbs.map((c, i) => {
            const last = i === crumbs.length - 1;
            return (
              <li key={i} className={last ? "current" : undefined}>
                {c.onClick && !last ? (
                  <button type="button" onClick={c.onClick} title={c.title ?? c.label}>
                    {c.label}
                  </button>
                ) : (
                  <span title={c.title ?? c.label} aria-current={last ? "page" : undefined}>
                    {c.label}
                  </span>
                )}
              </li>
            );
          })}
        </ol>
      </nav>
      {actions && <div className="console-detail-actions">{actions}</div>}
    </div>
  );
}

export function MetaGrid({ rows }: { rows: [string, ReactNode | null | undefined | false][] }) {
  const shown = rows.filter(([, v]) => v !== null && v !== undefined && v !== false && v !== "");
  if (shown.length === 0) return null;
  return (
    <dl className="console-meta-grid">
      {shown.map(([k, v]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd>{v}</dd>
        </div>
      ))}
    </dl>
  );
}
