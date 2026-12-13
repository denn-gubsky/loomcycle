import { useEffect, useState, type CSSProperties, type HTMLAttributes, type KeyboardEvent, type ReactNode } from "react";
import { useWebT } from "../../i18n";

// The two-pane consoles' shared parts (Ontology, Review): tree row, keyboard, pane
// rail, detail header and meta grid — the same parts the Documents page
// (@loomcycle/explorer) and the Memory page draw, on the explorer's global .etree-* /
// .pane-* classes, so every console reads as one.

export interface TreeItemProps {
  depth: number;
  expandable: boolean;
  expanded: boolean;
  onToggle: () => void;
  selected: boolean;
  onSelect: () => void;
  // tabbable: this row is the tree's one tab stop.
  tabbable: boolean;
  // icon fills the row's 16px icon column (a Review row's checkbox); absent → empty.
  icon?: ReactNode;
  name: ReactNode;
  title?: string;
  marks?: ReactNode;
  count?: ReactNode;
  className?: string;
  // rowProps go on the row itself (a drag source and drop target, RFC HU P3); the
  // row's own click, class, style and title win over them.
  rowProps?: HTMLAttributes<HTMLDivElement>;
  children?: ReactNode;
}

// TreeItem is one treeitem — a single line on a fixed grid (indent × depth | caret |
// icon | name | marks | count) — and, when expanded, its children. The whole row
// selects; the caret only folds.
export function TreeItem({
  depth,
  expandable,
  expanded,
  onToggle,
  selected,
  onSelect,
  tabbable,
  icon,
  name,
  title,
  marks,
  count,
  className,
  rowProps,
  children,
}: TreeItemProps) {
  const t = useWebT();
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
      <div
        {...rowProps}
        className="etree-row"
        style={{ "--etree-depth": depth } as CSSProperties}
        title={title}
        onClick={onSelect}
      >
        <button
          type="button"
          className="etree-caret"
          tabIndex={-1}
          aria-label={isOpen ? t("console.collapseRow") : t("console.expandRow")}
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
        <span className="etree-icon" aria-hidden={icon ? undefined : true}>
          {icon}
        </span>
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

// treeKeyDown is the explorer's tree keyboard handler: up / down move, right opens or
// steps in, left closes or steps out, Home / End jump, Enter / Space select, a letter
// jumps to the next row starting with it.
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
      move(
        order.find((el) =>
          el.querySelector(":scope > .etree-row > .etree-name")?.textContent?.trim().toLowerCase().startsWith(ch),
        ),
      );
    }
  }
  e.preventDefault();
  e.stopPropagation();
}

const CHEVRON_LEFT = <path d="M10 3.5L5.5 8l4.5 4.5" />;
const TREE_ICON = (
  <path d="M1.75 4.25v8a1 1 0 0 0 1 1h10.5a1 1 0 0 0 1-1v-6.5a1 1 0 0 0-1-1H8L6.5 3.25H2.75a1 1 0 0 0-1 1z" />
);

function Svg({ children }: { children: ReactNode }) {
  return (
    <svg
      width="16"
      height="16"
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.4"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {children}
    </svg>
  );
}

export function CollapseButton({ label, onClick }: { label: string; onClick: () => void }) {
  const t = useWebT();
  const text = t("console.collapsePane", { label });
  return (
    <button
      type="button"
      className="pane-collapse"
      onClick={onClick}
      aria-label={text}
      title={text}
    >
      <Svg>{CHEVRON_LEFT}</Svg>
    </button>
  );
}

// PaneRail is the collapsed left pane: one button that opens it again.
export function PaneRail({ label, onExpand }: { label: string; onExpand: () => void }) {
  const t = useWebT();
  const text = t("console.showPane", { label });
  return (
    <div className="pane-rail console-rail">
      <button
        type="button"
        className="pane-rail-button"
        onClick={onExpand}
        aria-label={text}
        title={text}
        aria-expanded={false}
      >
        <Svg>{TREE_ICON}</Svg>
      </button>
    </div>
  );
}

// usePersistedFlag is a boolean remembered in localStorage (the pane's collapsed
// state). Storage can be absent or throw, so every access falls back to the default.
export function usePersistedFlag(key: string, initial = false): [boolean, (v: boolean) => void] {
  const [v, setV] = useState<boolean>(() => {
    try {
      const s = localStorage.getItem(key);
      return s === null ? initial : s === "1";
    } catch {
      return initial;
    }
  });
  useEffect(() => {
    try {
      localStorage.setItem(key, v ? "1" : "0");
    } catch {
      // Not remembered; the pane still works for this visit.
    }
  }, [key, v]);
  return [v, setV];
}

export interface Crumb {
  label: string;
  title?: string;
  onClick?: () => void;
}

// DetailHeader is the right pane's one header line, like the document viewer's: the
// breadcrumb, then the entry's actions on the right.
export function DetailHeader({ crumbs, actions }: { crumbs: Crumb[]; actions?: ReactNode }) {
  const t = useWebT();
  return (
    <div className="console-detail-header">
      <nav className="console-crumbs" aria-label={t("console.breadcrumb")}>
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

// MetaGrid is the detail's compact label | value grid; a null value leaves its row out.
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
